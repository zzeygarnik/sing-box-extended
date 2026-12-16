package wireguard

import (
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"time"

	"github.com/sagernet/sing-box/option"
	M "github.com/sagernet/sing/common/metadata"
)

const (
	pqEnrollProtocol        = "zgrnk-awg-enroll/1"
	pqExporterLabel         = "EXPERIMENTAL-zgrnk-awg-psk-v1"
	pqExchangeLimit         = 15 * time.Second
	pqProbeTimeout          = 5 * time.Second
	pqDrainGrace            = 30 * time.Second
	pqDefaultRotateInterval = 24 * time.Hour
	pqDefaultHealthInterval = 2 * time.Minute
	pqReactiveCheckCooldown = 10 * time.Second
)

type pqConfig struct {
	serverAddr     M.Socksaddr
	tlsConfig      *tls.Config
	strict         bool
	rotateInterval time.Duration
	healthInterval time.Duration
}

func resolvePEM(inline, path string, readFile func(string) ([]byte, error)) ([]byte, error) {
	if inline != "" && path != "" {
		return nil, errors.New("inline PEM and file path are mutually exclusive")
	}
	if inline != "" {
		return []byte(inline), nil
	}
	if path == "" {
		return nil, errors.New("missing PEM material or file path")
	}
	return readFile(path)
}

func parsePQConfig(opts *option.WireGuardPQOptions, readFile func(string) ([]byte, error)) (*pqConfig, error) {
	if opts == nil || !opts.Enabled {
		return nil, nil
	}
	addrPort, err := netip.ParseAddrPort(opts.Address)
	if err != nil || !addrPort.Addr().Is4() || !addrPort.Addr().IsPrivate() {
		return nil, errors.New("pq.address must be a private IPv4 host:port inside the WireGuard tunnel")
	}
	if opts.ServerName == "" {
		return nil, errors.New("pq.server_name is required")
	}
	caPEM, err := resolvePEM(opts.CA, opts.CAPath, readFile)
	if err != nil {
		return nil, fmt.Errorf("load pq CA: %w", err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(caPEM) {
		return nil, errors.New("pq CA contains no valid certificates")
	}
	certPEM, err := resolvePEM(opts.Cert, opts.CertPath, readFile)
	if err != nil {
		return nil, fmt.Errorf("load pq client cert: %w", err)
	}
	keyPEM, err := resolvePEM(opts.Key, opts.KeyPath, readFile)
	if err != nil {
		return nil, fmt.Errorf("load pq client key: %w", err)
	}
	defer clear(keyPEM)
	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return nil, fmt.Errorf("parse pq client identity: %w", err)
	}
	rotate := time.Duration(opts.RotateInterval)
	if rotate <= 0 {
		rotate = pqDefaultRotateInterval
	}
	health := time.Duration(opts.HealthInterval)
	if health <= 0 {
		health = pqDefaultHealthInterval
	}
	return &pqConfig{
		serverAddr:     M.SocksaddrFromNetIP(addrPort),
		strict:         opts.Strict,
		rotateInterval: rotate,
		healthInterval: health,
		tlsConfig: &tls.Config{
			MinVersion:             tls.VersionTLS13,
			MaxVersion:             tls.VersionTLS13,
			CurvePreferences:       []tls.CurveID{tls.X25519MLKEM768},
			NextProtos:             []string{pqEnrollProtocol},
			RootCAs:                roots,
			ServerName:             opts.ServerName,
			Certificates:           []tls.Certificate{cert},
			SessionTicketsDisabled: true,
		},
	}, nil
}

func enrollPQ(ctx context.Context, dial func(context.Context, string, M.Socksaddr) (net.Conn, error), cfg *pqConfig) (netip.Prefix, string, string, error) {
	priv, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		return netip.Prefix{}, "", "", fmt.Errorf("generate ephemeral X25519 key: %w", err)
	}
	pub := priv.PublicKey().Bytes()

	exCtx, cancel := context.WithTimeout(ctx, pqExchangeLimit)
	defer cancel()

	raw, err := dial(exCtx, "tcp", cfg.serverAddr)
	if err != nil {
		return netip.Prefix{}, "", "", err
	}
	defer raw.Close()
	if deadline, ok := exCtx.Deadline(); ok {
		_ = raw.SetDeadline(deadline)
	}

	conn := tls.Client(raw, cfg.tlsConfig)
	if err := conn.HandshakeContext(exCtx); err != nil {
		return netip.Prefix{}, "", "", fmt.Errorf("authenticate PQ TLS peer: %w", err)
	}
	state := conn.ConnectionState()
	if state.Version != tls.VersionTLS13 || state.CurveID != tls.X25519MLKEM768 ||
		state.DidResume || state.NegotiatedProtocol != pqEnrollProtocol || len(state.VerifiedChains) == 0 {
		return netip.Prefix{}, "", "", errors.New("connection failed hybrid TLS 1.3 X25519MLKEM768 requirements")
	}

	if _, err := conn.Write(pub); err != nil {
		return netip.Prefix{}, "", "", fmt.Errorf("send ephemeral public key: %w", err)
	}
	var reply [5]byte
	if _, err := io.ReadFull(conn, reply[:]); err != nil {
		return netip.Prefix{}, "", "", fmt.Errorf("read PQ enrollment reply: %w", err)
	}
	if reply[0] != 1 {
		return netip.Prefix{}, "", "", errors.New("server rejected PQ enrollment")
	}
	ip := netip.AddrFrom4([4]byte{reply[1], reply[2], reply[3], reply[4]})
	if !ip.Is4() || !ip.IsPrivate() {
		return netip.Prefix{}, "", "", errors.New("server returned invalid private IPv4 address")
	}
	psk, err := state.ExportKeyingMaterial(pqExporterLabel, pub, 32)
	if err != nil {
		return netip.Prefix{}, "", "", fmt.Errorf("export PQ preshared key: %w", err)
	}
	defer clear(psk)

	privBytes := priv.Bytes()
	defer clear(privBytes)

	return netip.PrefixFrom(ip, 32), base64.StdEncoding.EncodeToString(privBytes), base64.StdEncoding.EncodeToString(psk), nil
}

// probePQEndpoint verifies end-to-end handshake and packet flow over an ephemeral
// PQ WireGuard endpoint by establishing a short TCP connection to the server's
// in-tunnel PQ listener and immediately closing it.
func probePQEndpoint(ctx context.Context, dial func(context.Context, string, M.Socksaddr) (net.Conn, error), serverAddr M.Socksaddr) error {
	probeCtx, cancel := context.WithTimeout(ctx, pqProbeTimeout)
	defer cancel()
	conn, err := dial(probeCtx, "tcp", serverAddr)
	if err != nil {
		return err
	}
	_ = conn.Close()
	return nil
}
