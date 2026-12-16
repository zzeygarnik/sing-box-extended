package wireguard

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"io"
	"math/big"
	"net"
	"net/netip"
	"testing"
	"time"

	"github.com/sagernet/sing-box/option"
	M "github.com/sagernet/sing/common/metadata"
	"github.com/stretchr/testify/require"
)

func TestParsePQConfigInlineAndRejectedFallbacks(t *testing.T) {
	t.Parallel()
	caPEM, srvCert, cliCertPEM, cliKeyPEM := testPQIdentities(t)

	cfg, err := parsePQConfig(&option.WireGuardPQOptions{
		Enabled:    true,
		Address:    "10.14.15.1:4433",
		ServerName: "vps.zgrnk.internal",
		CA:         string(caPEM),
		Cert:       string(cliCertPEM),
		Key:        string(cliKeyPEM),
	}, nil)
	require.NoError(t, err)
	require.NotNil(t, cfg)
	require.Equal(t, pqDefaultRotateInterval, cfg.rotateInterval)
	require.Equal(t, pqDefaultHealthInterval, cfg.healthInterval)
	require.False(t, cfg.strict)
	require.Equal(t, []tls.CurveID{tls.X25519MLKEM768}, cfg.tlsConfig.CurvePreferences)
	require.Equal(t, []string{pqEnrollProtocol}, cfg.tlsConfig.NextProtos)

	strictCfg, err := parsePQConfig(&option.WireGuardPQOptions{
		Enabled:        true,
		Strict:         true,
		Address:        "10.14.15.1:4433",
		ServerName:     "vps.zgrnk.internal",
		CA:             string(caPEM),
		Cert:           string(cliCertPEM),
		Key:            string(cliKeyPEM),
		HealthInterval: 30 * 1e9,
	}, nil)
	require.NoError(t, err)
	require.True(t, strictCfg.strict)
	require.Equal(t, 30*time.Second, strictCfg.healthInterval)

	_, err = parsePQConfig(&option.WireGuardPQOptions{
		Enabled:    true,
		Address:    "8.8.8.8:4433",
		ServerName: "vps.zgrnk.internal",
		CA:         string(caPEM),
		Cert:       string(cliCertPEM),
		Key:        string(cliKeyPEM),
	}, nil)
	require.Error(t, err)

	_, err = parsePQConfig(&option.WireGuardPQOptions{
		Enabled:    true,
		Address:    "10.14.15.1:4433",
		ServerName: "vps.zgrnk.internal",
		CA:         string(caPEM),
		CAPath:     "/etc/ca.pem",
		Cert:       string(cliCertPEM),
		Key:        string(cliKeyPEM),
	}, nil)
	require.Error(t, err)

	_ = srvCert
}

func TestEnrollPQHandshakeAndKeyDerivation(t *testing.T) {
	t.Parallel()
	caPEM, srvCert, cliCertPEM, cliKeyPEM := testPQIdentities(t)

	cfg, err := parsePQConfig(&option.WireGuardPQOptions{
		Enabled:    true,
		Address:    "10.14.15.1:4433",
		ServerName: "vps.zgrnk.internal",
		CA:         string(caPEM),
		Cert:       string(cliCertPEM),
		Key:        string(cliKeyPEM),
	}, nil)
	require.NoError(t, err)

	roots := x509.NewCertPool()
	require.True(t, roots.AppendCertsFromPEM(caPEM))
	srvTLS := &tls.Config{
		MinVersion:             tls.VersionTLS13,
		MaxVersion:             tls.VersionTLS13,
		CurvePreferences:       []tls.CurveID{tls.X25519MLKEM768},
		NextProtos:             []string{pqEnrollProtocol},
		Certificates:           []tls.Certificate{srvCert},
		ClientAuth:             tls.RequireAndVerifyClientCert,
		ClientCAs:              roots,
		SessionTicketsDisabled: true,
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer ln.Close()

	type srvOut struct {
		psk []byte
		err error
	}
	resCh := make(chan srvOut, 1)
	go func() {
		raw, acceptErr := ln.Accept()
		if acceptErr != nil {
			resCh <- srvOut{err: acceptErr}
			return
		}
		defer raw.Close()
		tc := tls.Server(raw, srvTLS)
		if hsErr := tc.Handshake(); hsErr != nil {
			resCh <- srvOut{err: hsErr}
			return
		}
		var pub [32]byte
		if _, rErr := io.ReadFull(tc, pub[:]); rErr != nil {
			resCh <- srvOut{err: rErr}
			return
		}
		state := tc.ConnectionState()
		psk, eErr := state.ExportKeyingMaterial(pqExporterLabel, pub[:], 32)
		if eErr != nil {
			resCh <- srvOut{err: eErr}
			return
		}
		_, wErr := tc.Write([]byte{1, 10, 14, 15, 130})
		resCh <- srvOut{psk: psk, err: wErr}
	}()

	dial := func(ctx context.Context, network string, _ M.Socksaddr) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, network, ln.Addr().String())
	}

	prefix, privB64, pskB64, err := enrollPQ(context.Background(), dial, cfg)
	require.NoError(t, err)
	srvRes := <-resCh
	require.NoError(t, srvRes.err)

	require.Equal(t, netip.MustParsePrefix("10.14.15.130/32"), prefix)
	privRaw, err := base64.StdEncoding.DecodeString(privB64)
	require.NoError(t, err)
	require.Len(t, privRaw, 32)
	pskRaw, err := base64.StdEncoding.DecodeString(pskB64)
	require.NoError(t, err)
	require.True(t, bytes.Equal(srvRes.psk, pskRaw))
}

func TestProbePQEndpointAndStrictMode(t *testing.T) {
	t.Parallel()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer ln.Close()
	go func() {
		conn, aErr := ln.Accept()
		if aErr == nil {
			_ = conn.Close()
		}
	}()

	dialOK := func(ctx context.Context, network string, _ M.Socksaddr) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, network, ln.Addr().String())
	}
	err = probePQEndpoint(context.Background(), dialOK, M.ParseSocksaddr("10.14.15.1:4433"))
	require.NoError(t, err)

	dialFail := func(ctx context.Context, _ string, _ M.Socksaddr) (net.Conn, error) {
		return nil, context.DeadlineExceeded
	}
	err = probePQEndpoint(context.Background(), dialFail, M.ParseSocksaddr("10.14.15.1:4433"))
	require.Error(t, err)

	ep := &Endpoint{pqCfg: &pqConfig{strict: true}}
	ep.started.Store(true)
	ep.active.Store(ep.endpoint)
	_, err = ep.activeEndpoint()
	require.Error(t, err)

	ep.pqCfg.strict = false
	got, err := ep.activeEndpoint()
	require.NoError(t, err)
	require.Equal(t, ep.endpoint, got)
}

func testPQIdentities(t *testing.T) ([]byte, tls.Certificate, []byte, []byte) {
	t.Helper()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	now := time.Now()
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(time.Hour),
		KeyUsage:              x509.KeyUsageCertSign,
		IsCA:                  true,
		BasicConstraintsValid: true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	require.NoError(t, err)
	caCert, err := x509.ParseCertificate(caDER)
	require.NoError(t, err)
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})

	issue := func(serial int64, name string, usage x509.ExtKeyUsage) ([]byte, []byte, tls.Certificate) {
		key, gErr := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		require.NoError(t, gErr)
		tmpl := &x509.Certificate{
			SerialNumber: big.NewInt(serial),
			NotBefore:    now.Add(-time.Hour),
			NotAfter:     now.Add(time.Hour),
			DNSNames:     []string{name},
			KeyUsage:     x509.KeyUsageDigitalSignature,
			ExtKeyUsage:  []x509.ExtKeyUsage{usage},
		}
		der, cErr := x509.CreateCertificate(rand.Reader, tmpl, caCert, &key.PublicKey, caKey)
		require.NoError(t, cErr)
		kDER, mErr := x509.MarshalECPrivateKey(key)
		require.NoError(t, mErr)
		cPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
		kPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kDER})
		pair, pErr := tls.X509KeyPair(cPEM, kPEM)
		require.NoError(t, pErr)
		return cPEM, kPEM, pair
	}

	_, _, srvCert := issue(2, "vps.zgrnk.internal", x509.ExtKeyUsageServerAuth)
	cliCertPEM, cliKeyPEM, _ := issue(3, "client.zgrnk.internal", x509.ExtKeyUsageClientAuth)
	return caPEM, srvCert, cliCertPEM, cliKeyPEM
}
