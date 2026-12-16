package wireguard

import (
	"context"
	"net"
	"net/netip"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/adapter/endpoint"
	"github.com/sagernet/sing-box/common/dialer"
	"github.com/sagernet/sing-box/common/iponly"
	C "github.com/sagernet/sing-box/constant"
	"github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing-box/option"
	"github.com/sagernet/sing-box/transport/wireguard"
	"github.com/sagernet/sing-tun"
	"github.com/sagernet/sing/common"
	"github.com/sagernet/sing/common/bufio"
	E "github.com/sagernet/sing/common/exceptions"
	"github.com/sagernet/sing/common/logger"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
	"github.com/sagernet/sing/service"
	"github.com/sagernet/sing/service/filemanager"
)

var (
	_ adapter.OutboundWithPreferredRoutes = (*Endpoint)(nil)
	_ adapter.InterfaceUpdateListener     = (*Endpoint)(nil)
	_ dialer.PacketDialerWithDestination  = (*Endpoint)(nil)
)

func RegisterEndpoint(registry *endpoint.Registry) {
	endpoint.Register[option.WireGuardEndpointOptions](registry, C.TypeWireGuard, NewEndpoint)
}

type Endpoint struct {
	endpoint.Adapter
	ctx            context.Context
	router         adapter.Router
	dnsRouter      adapter.DNSRouter
	logger         logger.ContextLogger
	localAddresses []netip.Prefix
	pqAddrs        atomic.Pointer[[]netip.Prefix]
	endpoint       *wireguard.Endpoint
	active         atomic.Pointer[wireguard.Endpoint]
	baseOptions    wireguard.EndpointOptions
	pqCfg          *pqConfig
	pqMu           sync.Mutex
	ephemeral      *wireguard.Endpoint
	draining       *wireguard.Endpoint
	pqCancel       context.CancelFunc
	pqDone         chan struct{}
	pqCheckCh      chan struct{}
	bindAccess     sync.Mutex
	started        atomic.Bool
}

func NewEndpoint(ctx context.Context, router adapter.Router, logger log.ContextLogger, tag string, options option.WireGuardEndpointOptions) (adapter.Endpoint, error) {
	readKeyFile := func(path string) ([]byte, error) {
		return filemanager.ReadFile(ctx, path)
	}
	privateKey, keyErr := resolveKey(options.PrivateKey, options.PrivateKeyPath, readKeyFile)
	if keyErr != nil {
		return nil, E.Cause(keyErr, "load WireGuard private key")
	}
	peers := slices.Clone(options.Peers)
	for index := range peers {
		peer := &peers[index]
		peer.PreSharedKey, keyErr = resolveKey(peer.PreSharedKey, peer.PreSharedKeyPath, readKeyFile)
		if keyErr != nil {
			return nil, E.Cause(keyErr, "load WireGuard preshared key for peer ", index)
		}
	}
	pqCfg, pqErr := parsePQConfig(options.PQ, readKeyFile)
	if pqErr != nil {
		return nil, E.Cause(pqErr, "configure WireGuard PQ-PSK")
	}
	// Ensure packets (including 1454 B hybrid TLS ClientHello) fit under 1500-byte outer MTU after AWG S4 padding.
	if options.Amnezia != nil && options.Amnezia.S4 > 0 && options.Amnezia.S4 < 1200 {
		safeMTU := uint32(1400 - options.Amnezia.S4)
		if options.MTU == 0 || options.MTU > safeMTU {
			options.MTU = safeMTU
		}
	}
	if pqCfg != nil {
		if options.System {
			return nil, E.New("WireGuard PQ-PSK requires gvisor userspace mode (system=false)")
		}
		if len(peers) != 1 {
			return nil, E.New("WireGuard PQ-PSK requires exactly one peer")
		}
	}
	ep := &Endpoint{
		Adapter:        endpoint.NewAdapterWithDialerOptions(C.TypeWireGuard, tag, []string{N.NetworkTCP, N.NetworkUDP}, options.DialerOptions),
		ctx:            ctx,
		router:         router,
		dnsRouter:      service.FromContext[adapter.DNSRouter](ctx),
		logger:         logger,
		localAddresses: options.Address,
	}
	if options.Detour != "" && options.ListenPort != 0 {
		return nil, E.New("`listen_port` is conflict with `detour`")
	}
	outboundDialer, err := dialer.NewWithOptions(dialer.Options{
		Context: ctx,
		Options: options.DialerOptions,
		RemoteIsDomain: common.Any(options.Peers, func(it option.WireGuardPeer) bool {
			return !M.ParseAddr(it.Address).IsValid()
		}),
		ResolverOnDetour: true,
	})
	if err != nil {
		return nil, err
	}
	var udpTimeout time.Duration
	if options.UDPTimeout != 0 {
		udpTimeout = time.Duration(options.UDPTimeout)
	} else {
		udpTimeout = C.UDPTimeout
	}
	var amnezia *wireguard.AmneziaOptions
	if options.Amnezia != nil {
		amnezia = &wireguard.AmneziaOptions{
			JC:                     options.Amnezia.JC,
			JMin:                   options.Amnezia.JMin,
			JMax:                   options.Amnezia.JMax,
			S1:                     options.Amnezia.S1,
			S2:                     options.Amnezia.S2,
			S3:                     options.Amnezia.S3,
			S4:                     options.Amnezia.S4,
			H1:                     options.Amnezia.H1,
			H2:                     options.Amnezia.H2,
			H3:                     options.Amnezia.H3,
			H4:                     options.Amnezia.H4,
			I1:                     options.Amnezia.I1,
			I2:                     options.Amnezia.I2,
			I3:                     options.Amnezia.I3,
			I4:                     options.Amnezia.I4,
			I5:                     options.Amnezia.I5,
			RandomTrailers:         options.Amnezia.RandomTrailers,
			HeaderProtectionKey:    options.Amnezia.HeaderProtectionKey,
			ContentPaddingAddition: options.Amnezia.ContentPaddingAddition,
			RekeyAfterTime:         options.Amnezia.RekeyAfterTime,
			RekeyTimeout:           options.Amnezia.RekeyTimeout,
			RejectAfterTime:        options.Amnezia.RejectAfterTime,
			KeepaliveTimeout:       options.Amnezia.KeepaliveTimeout,
			MaxHandshakeAttempts:   options.Amnezia.MaxHandshakeAttempts,
		}
	}
	networkManager := service.FromContext[adapter.NetworkManager](ctx)
	baseOptions := wireguard.EndpointOptions{
		Context:         ctx,
		Logger:          logger,
		System:          options.System,
		Handler:         ep,
		UDPTimeout:      udpTimeout,
		ICMPTimeout:     C.ICMPTimeout,
		UDPMapping:      tun.NATMapping(options.UDPMapping),
		UDPFiltering:    tun.NATFiltering(options.UDPFiltering),
		UDPNATMax:       options.UDPNATMax,
		InterfaceFinder: networkManager.InterfaceFinder(),
		EgressPoolOptions: tun.UDPEgressPoolOptions{
			Logger:           logger,
			InterfaceFinder:  networkManager.InterfaceFinder(),
			InterfaceMonitor: networkManager.InterfaceMonitor(),
			ExcludeInterface: options.Name,
			IsExempt: func() bool {
				return networkManager.AutoRedirectOutputMark() != 0
			},
		},
		Dialer: outboundDialer,
		CreateDialer: func(interfaceName string) N.Dialer {
			return common.Must1(dialer.NewDefault(ctx, option.DialerOptions{
				AbstractDialerOptions: option.AbstractDialerOptions{
					BindInterface: interfaceName,
				},
			}))
		},
		Tag:        tag,
		Name:       options.Name,
		MTU:        options.MTU,
		Address:    options.Address,
		PrivateKey: privateKey,
		ListenPort: options.ListenPort,
		ResolvePeer: func(domain string) ([]netip.Addr, error) {
			return ep.dnsRouter.Lookup(ctx, domain, outboundDialer.(dialer.ResolveDialer).QueryOptions())
		},
		Peers: common.Map(peers, func(it option.WireGuardPeer) wireguard.PeerOptions {
			return wireguard.PeerOptions{
				Endpoint:                    M.ParseSocksaddrHostPort(it.Address, it.Port),
				PublicKey:                   it.PublicKey,
				PreSharedKey:                it.PreSharedKey,
				AllowedIPs:                  it.AllowedIPs,
				PersistentKeepaliveInterval: it.PersistentKeepaliveInterval,
			}
		}),
		Workers:                    options.Workers,
		PreallocatedBuffersPerPool: options.PreallocatedBuffersPerPool,
		DisablePauses:              options.DisablePauses,
		Amnezia:                    amnezia,
	}
	wgEndpoint, err := wireguard.NewEndpoint(baseOptions)
	if err != nil {
		return nil, err
	}
	ep.baseOptions = baseOptions
	ep.pqCfg = pqCfg
	ep.endpoint = wgEndpoint
	ep.active.Store(wgEndpoint)
	addrs := slices.Clone(ep.localAddresses)
	ep.pqAddrs.Store(&addrs)
	return ep, nil
}

func (w *Endpoint) Start(stage adapter.StartStage) error {
	switch stage {
	case adapter.StartStateStart:
		return w.endpoint.Start(false)
	case adapter.StartStatePostStart:
		err := w.endpoint.Start(true)
		if err != nil {
			return err
		}
		w.started.Store(true)
		if w.pqCfg != nil {
			pqCtx, cancel := context.WithCancel(w.ctx)
			w.pqCancel = cancel
			w.pqDone = make(chan struct{})
			w.pqCheckCh = make(chan struct{}, 1)
			go w.runPQLoop(pqCtx)
		}
	}
	return nil
}

func (w *Endpoint) Close() error {
	w.bindAccess.Lock()
	w.started.Store(false)
	w.bindAccess.Unlock()
	if w.pqCancel != nil {
		w.pqCancel()
		<-w.pqDone
	}
	w.bindAccess.Lock()
	w.pqMu.Lock()
	eph := w.ephemeral
	w.ephemeral = nil
	drain := w.draining
	w.draining = nil
	w.active.Store(w.endpoint)
	w.pqMu.Unlock()
	var ephErr, drainErr error
	if eph != nil {
		ephErr = eph.Close()
	}
	if drain != nil {
		drainErr = drain.Close()
	}
	w.bindAccess.Unlock()
	return E.Errors(ephErr, drainErr, w.endpoint.Close())
}

func (w *Endpoint) InterfaceUpdated(ctx context.Context) {
	if !w.started.Load() {
		return
	}
	go w.updateBind(ctx)
}

func (w *Endpoint) updateBind(ctx context.Context) {
	w.bindAccess.Lock()
	defer w.bindAccess.Unlock()
	if ctx.Err() != nil || !w.started.Load() {
		return
	}
	if err := w.endpoint.BindUpdate(); err != nil {
		w.logger.Error(E.Cause(err, "update bind"))
	}
	w.pqMu.Lock()
	eph := w.ephemeral
	w.pqMu.Unlock()
	if eph != nil {
		if err := eph.BindUpdate(); err != nil {
			w.logger.Error(E.Cause(err, "update PQ bind"))
		}
		w.notifyPQCheck()
	}
}

func (w *Endpoint) notifyPQCheck() {
	if w.pqCheckCh == nil {
		return
	}
	select {
	case w.pqCheckCh <- struct{}{}:
	default:
	}
}

func (w *Endpoint) currentEphemeral() *wireguard.Endpoint {
	w.pqMu.Lock()
	defer w.pqMu.Unlock()
	return w.ephemeral
}

func (w *Endpoint) deactivateEphemeral(target *wireguard.Endpoint) {
	w.bindAccess.Lock()
	defer w.bindAccess.Unlock()
	w.pqMu.Lock()
	if w.ephemeral != target {
		w.pqMu.Unlock()
		return
	}
	w.ephemeral = nil
	addrs := slices.Clone(w.localAddresses)
	w.pqAddrs.Store(&addrs)
	w.active.Store(w.endpoint)
	w.pqMu.Unlock()
	if target != nil {
		_ = target.Close()
	}
}

func (w *Endpoint) closeDraining(target *wireguard.Endpoint) {
	w.bindAccess.Lock()
	defer w.bindAccess.Unlock()
	w.pqMu.Lock()
	if w.draining != target {
		w.pqMu.Unlock()
		return
	}
	w.draining = nil
	w.pqMu.Unlock()
	if target != nil {
		_ = target.Close()
	}
}

func (w *Endpoint) isLocalAddress(addr netip.Addr) bool {
	if ptr := w.pqAddrs.Load(); ptr != nil {
		for _, localPrefix := range *ptr {
			if localPrefix.Contains(addr) {
				return true
			}
		}
	}
	return false
}

func (w *Endpoint) runPQLoop(ctx context.Context) {
	defer close(w.pqDone)
	backoff := time.Second
	for {
		if err := w.enrollAndActivate(ctx); err != nil {
			if ctx.Err() != nil {
				return
			}
			w.logger.Warn("WireGuard PQ-PSK enrollment failed, keeping bootstrap: ", err)
			timer := time.NewTimer(backoff)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
			if backoff < 30*time.Second {
				backoff = min(backoff*2, 30*time.Second)
			}
			continue
		}
		backoff = time.Second
		if !w.monitorEphemeral(ctx) {
			return
		}
	}
}

// monitorEphemeral watches the active ephemeral PQ peer until rotateInterval expires
// or liveness probing detects that the server lost/evicted the peer. Returns true to
// trigger re-enrollment, false when ctx is cancelled.
func (w *Endpoint) monitorEphemeral(ctx context.Context) bool {
	rotateTimer := time.NewTimer(w.pqCfg.rotateInterval)
	defer rotateTimer.Stop()
	healthTimer := time.NewTimer(w.pqCfg.healthInterval)
	defer healthTimer.Stop()
	var lastProbe time.Time

	for {
		select {
		case <-ctx.Done():
			return false
		case <-rotateTimer.C:
			return true
		case <-healthTimer.C:
			if !w.verifyActiveEphemeral(ctx) {
				return ctx.Err() == nil
			}
			lastProbe = time.Now()
			healthTimer.Reset(w.pqCfg.healthInterval)
		case <-w.pqCheckCh:
			if time.Since(lastProbe) < pqReactiveCheckCooldown {
				continue
			}
			if !w.verifyActiveEphemeral(ctx) {
				return ctx.Err() == nil
			}
			lastProbe = time.Now()
			if !healthTimer.Stop() {
				select {
				case <-healthTimer.C:
				default:
				}
			}
			healthTimer.Reset(w.pqCfg.healthInterval)
		}
	}
}

func (w *Endpoint) verifyActiveEphemeral(ctx context.Context) bool {
	eph := w.currentEphemeral()
	if eph == nil {
		return false
	}
	err := probePQEndpoint(ctx, eph.DialContext, w.pqCfg.serverAddr)
	if err == nil {
		return true
	}
	if ctx.Err() != nil {
		return false
	}
	// Retry once after 1s to avoid reacting to a single transient UDP drop.
	retryTimer := time.NewTimer(time.Second)
	select {
	case <-ctx.Done():
		retryTimer.Stop()
		return false
	case <-retryTimer.C:
	}
	if err = probePQEndpoint(ctx, eph.DialContext, w.pqCfg.serverAddr); err == nil {
		return true
	}
	if ctx.Err() != nil {
		return false
	}
	w.logger.Warn("WireGuard PQ-PSK ephemeral tunnel unhealthy, re-enrolling: ", err)
	w.deactivateEphemeral(eph)
	return false
}

func (w *Endpoint) enrollAndActivate(ctx context.Context) error {
	prefix, privB64, pskB64, err := enrollPQ(ctx, w.endpoint.DialContext, w.pqCfg)
	if err != nil {
		return err
	}
	epOpts := w.baseOptions
	epOpts.Address = []netip.Prefix{prefix}
	epOpts.PrivateKey = privB64
	epOpts.ListenPort = 0
	epOpts.Peers = slices.Clone(w.baseOptions.Peers)
	epOpts.Peers[0].PreSharedKey = pskB64

	newEp, err := wireguard.NewEndpoint(epOpts)
	if err != nil {
		return E.Cause(err, "create ephemeral PQ WireGuard endpoint")
	}
	if err := newEp.Start(false); err != nil {
		_ = newEp.Close()
		return E.Cause(err, "start ephemeral PQ WireGuard endpoint")
	}
	if err := newEp.Start(true); err != nil {
		_ = newEp.Close()
		return E.Cause(err, "post-start ephemeral PQ WireGuard endpoint")
	}
	if err := probePQEndpoint(ctx, newEp.DialContext, w.pqCfg.serverAddr); err != nil {
		_ = newEp.Close()
		return E.Cause(err, "verify ephemeral PQ WireGuard tunnel")
	}

	w.bindAccess.Lock()
	w.pqMu.Lock()
	if ctx.Err() != nil {
		w.pqMu.Unlock()
		w.bindAccess.Unlock()
		_ = newEp.Close()
		return ctx.Err()
	}
	old := w.ephemeral
	prevDrain := w.draining
	w.ephemeral = newEp
	w.draining = old
	addrs := append(slices.Clone(w.localAddresses), prefix)
	w.pqAddrs.Store(&addrs)
	w.active.Store(newEp)
	w.pqMu.Unlock()
	w.bindAccess.Unlock()

	if prevDrain != nil {
		_ = prevDrain.Close()
	}
	w.logger.Info("WireGuard PQ-PSK active on ", prefix)
	if old != nil {
		go func(drainEp *wireguard.Endpoint) {
			timer := time.NewTimer(pqDrainGrace)
			select {
			case <-ctx.Done():
				timer.Stop()
			case <-timer.C:
			}
			w.closeDraining(drainEp)
		}(old)
	}
	return nil
}

func (w *Endpoint) activeEndpoint() (*wireguard.Endpoint, error) {
	if !w.started.Load() {
		return nil, E.New("WireGuard is not ready yet")
	}
	ep := w.active.Load()
	if w.pqCfg != nil && w.pqCfg.strict && ep == w.endpoint {
		return nil, E.New("WireGuard PQ-PSK is not active yet (strict mode)")
	}
	return ep, nil
}

func (w *Endpoint) PreMatchFlow(network string, destination netip.Addr) adapter.PreMatchAction {
	return adapter.PreMatchFlow
}

func (w *Endpoint) PortAddresses() (netip.Addr, netip.Addr) {
	return w.endpoint.PortAddresses()
}

func (w *Endpoint) PortMTU() uint32 {
	return w.endpoint.PortMTU()
}

func (w *Endpoint) AttachReturn(returnPath tun.Return) error {
	return w.endpoint.AttachReturn(returnPath)
}

func (w *Endpoint) DetachReturn(returnPath tun.Return) error {
	return w.endpoint.DetachReturn(returnPath)
}

func (w *Endpoint) JudgeFlow(network uint8, source netip.AddrPort, destination netip.AddrPort, firstPacket []byte) tun.FlowVerdict {
	if w.isLocalAddress(destination.Addr()) {
		return tun.FlowVerdict{Action: tun.ActionAccept}
	}
	return adapter.JudgeFlow(w.router, w.Tag(), w.Type(), network, source, destination, firstPacket)
}

func (w *Endpoint) NewDNSPacket(payload []byte, source M.Socksaddr, destination M.Socksaddr, writer N.PacketWriter) {
	ctx := log.ContextWithNewID(w.ctx)
	var metadata adapter.InboundContext
	metadata.Inbound = w.Tag()
	metadata.InboundType = w.Type()
	metadata.Network = N.NetworkUDP
	metadata.Source = source
	metadata.Destination = destination
	metadata.Protocol = C.ProtocolDNS
	w.logger.InfoContext(ctx, "inbound DNS packet from ", source)
	w.router.HijackDNSPacket(ctx, payload, writer, metadata)
}

func (w *Endpoint) WritePackets(packets [][]byte) error {
	ep, err := w.activeEndpoint()
	if err != nil {
		return err
	}
	return ep.WritePackets(packets)
}

func (w *Endpoint) NewConnectionEx(ctx context.Context, conn net.Conn, source M.Socksaddr, destination M.Socksaddr, onClose N.CloseHandlerFunc) {
	var metadata adapter.InboundContext
	metadata.Inbound = w.Tag()
	metadata.InboundType = w.Type()
	metadata.Source = source
	if w.isLocalAddress(destination.Addr) {
		metadata.OriginDestination = destination
		if destination.Addr.Is4() {
			destination.Addr = netip.AddrFrom4([4]uint8{127, 0, 0, 1})
		} else {
			destination.Addr = netip.IPv6Loopback()
		}
	}
	metadata.Destination = destination
	w.logger.InfoContext(ctx, "inbound connection from ", source)
	w.logger.InfoContext(ctx, "inbound connection to ", metadata.Destination)
	w.router.RouteConnectionEx(ctx, conn, metadata, onClose)
}

func (w *Endpoint) NewPacketConnectionEx(ctx context.Context, conn N.PacketConn, source M.Socksaddr, destination M.Socksaddr, onClose N.CloseHandlerFunc) {
	var metadata adapter.InboundContext
	metadata.Inbound = w.Tag()
	metadata.InboundType = w.Type()
	metadata.Source = source
	metadata.Destination = destination
	if w.isLocalAddress(destination.Addr) {
		metadata.OriginDestination = destination
		if destination.Addr.Is4() {
			metadata.Destination.Addr = netip.AddrFrom4([4]uint8{127, 0, 0, 1})
		} else {
			metadata.Destination.Addr = netip.IPv6Loopback()
		}
		conn = bufio.NewNATPacketConn(bufio.NewNetPacketConn(conn), metadata.OriginDestination, metadata.Destination)
	}
	w.logger.InfoContext(ctx, "inbound packet connection from ", source)
	w.logger.InfoContext(ctx, "inbound packet connection to ", destination)
	w.router.RoutePacketConnectionEx(ctx, conn, metadata, onClose)
}

func (w *Endpoint) DialContext(ctx context.Context, network string, destination M.Socksaddr) (net.Conn, error) {
	switch network {
	case N.NetworkTCP:
		w.logger.InfoContext(ctx, "outbound connection to ", destination)
	case N.NetworkUDP:
		w.logger.InfoContext(ctx, "outbound packet connection to ", destination)
	}
	ep, err := w.activeEndpoint()
	if err != nil {
		return nil, err
	}
	var conn net.Conn
	if destination.IsDomain() {
		destinationAddresses, lookupErr := w.dnsRouter.Lookup(ctx, destination.Fqdn, adapter.DNSQueryOptions{})
		if lookupErr != nil {
			return nil, lookupErr
		}
		conn, err = N.DialSerial(ctx, ep, network, destination, destinationAddresses)
	} else if !destination.Addr.IsValid() {
		return nil, E.New("invalid destination: ", destination)
	} else {
		conn, err = ep.DialContext(ctx, network, destination)
	}
	if err != nil && ep != w.endpoint && ctx.Err() == nil {
		w.notifyPQCheck()
	}
	return conn, err
}

func (w *Endpoint) ListenPacketWithDestination(ctx context.Context, destination M.Socksaddr) (net.PacketConn, netip.Addr, error) {
	w.logger.InfoContext(ctx, "outbound packet connection to ", destination)
	ep, err := w.activeEndpoint()
	if err != nil {
		return nil, netip.Addr{}, err
	}
	if destination.IsDomain() {
		destinationAddresses, err := w.dnsRouter.Lookup(ctx, destination.Fqdn, adapter.DNSQueryOptions{})
		if err != nil {
			return nil, netip.Addr{}, err
		}
		packetConn, destinationAddress, err := N.ListenSerial(ctx, ep, destination, destinationAddresses)
		if err != nil {
			return nil, netip.Addr{}, err
		}
		return iponly.NewPacketConn(w.logger, packetConn), destinationAddress, nil
	}
	packetConn, err := ep.ListenPacket(ctx, destination)
	if err != nil {
		return nil, netip.Addr{}, err
	}
	if destination.IsIP() {
		return iponly.NewPacketConn(w.logger, packetConn), destination.Addr, nil
	}
	return iponly.NewPacketConn(w.logger, packetConn), netip.Addr{}, nil
}

func (w *Endpoint) ListenPacket(ctx context.Context, destination M.Socksaddr) (net.PacketConn, error) {
	packetConn, destinationAddress, err := w.ListenPacketWithDestination(ctx, destination)
	if err != nil {
		return nil, err
	}
	if destinationAddress.IsValid() && destination != M.SocksaddrFrom(destinationAddress, destination.Port) {
		return bufio.NewNATPacketConn(bufio.NewPacketConn(packetConn), M.SocksaddrFrom(destinationAddress, destination.Port), destination), nil
	}
	return packetConn, nil
}

func (w *Endpoint) PreferredDomain(metadata *adapter.InboundContext, domain string) bool {
	return false
}

func (w *Endpoint) PreferredAddress(metadata *adapter.InboundContext, address netip.Addr) bool {
	if !w.started.Load() {
		return false
	}
	return w.active.Load().Lookup(address) != nil
}
