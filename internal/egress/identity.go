package egress

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"errors"
	"fmt"
	"math/big"
	"net"
	"slices"
	"strings"
	"time"
)

// identity is what a gate shows to its browser in place of every server. It is
// one key, made for one browser and only ever in memory. There is no authority
// that could sign for another key: each certificate signs itself.
type identity struct {
	key         *ecdsa.PrivateKey
	fingerprint string // of the public key, the way Chrome wants it
}

func newIdentity() (*identity, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("create a key: %w", err)
	}
	public, err := x509.MarshalPKIXPublicKey(key.Public())
	if err != nil {
		return nil, fmt.Errorf("encode a key: %w", err)
	}
	sum := sha256.Sum256(public)

	return &identity{key: key, fingerprint: base64.StdEncoding.EncodeToString(sum[:])}, nil
}

func (id *identity) certificate(host string) (*tls.Certificate, error) {
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 120))
	if err != nil {
		return nil, fmt.Errorf("create a certificate: %w", err)
	}
	template := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{Organization: []string{"navigo"}, CommonName: "navigo"},
		NotBefore:    time.Now().Add(-24 * time.Hour),
		NotAfter:     time.Now().Add(30 * 24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	if ip := net.ParseIP(host); ip != nil {
		template.IPAddresses = []net.IP{ip}
	} else {
		template.DNSNames = []string{strings.TrimSuffix(host, ".")}
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, id.key.Public(), id.key)
	if err != nil {
		return nil, fmt.Errorf("create a certificate: %w", err)
	}

	return &tls.Certificate{Certificate: [][]byte{der}, PrivateKey: id.key}, nil
}

// serverConfig is for a browser that asked for a connection to host. It refuses
// one that then names another server, or that is not for HTTP.
func (id *identity) serverConfig(host string) *tls.Config {
	want := strings.TrimSuffix(host, ".")
	if net.ParseIP(host) != nil {
		want = "" // an address is not named
	}

	return &tls.Config{
		MinVersion:             tls.VersionTLS13,
		NextProtos:             []string{"http/1.1"},
		SessionTicketsDisabled: true,
		GetCertificate: func(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
			if !strings.EqualFold(hello.ServerName, want) {
				return nil, errors.New("the browser names another server than it connects to")
			}
			// WebRTC also comes this way, for a relay over TCP.
			if !slices.Contains(hello.SupportedProtos, "http/1.1") {
				return nil, errors.New("not HTTP")
			}

			return id.certificate(host)
		},
	}
}
