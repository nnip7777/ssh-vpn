package ssh

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"os"
	"time"
)

// ServerTLSConfig loads the TLS certificate for the SSH-over-TLS listener,
// generating a self-signed one on first use (F1/F2 — the client pins the
// fingerprint via TOFU, so a public CA is not required).
func ServerTLSConfig(certFile, keyFile string) (*tls.Config, error) {
	if certFile == "" {
		certFile = "tls_cert.pem"
	}
	if keyFile == "" {
		keyFile = "tls_key.pem"
	}
	cert, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		if !os.IsNotExist(err) {
			// LoadX509KeyPair wraps path errors — try generating when files absent.
			if _, statErr := os.Stat(certFile); statErr != nil {
				if genErr := generateSelfSigned(certFile, keyFile); genErr != nil {
					return nil, fmt.Errorf("load cert: %w (generate: %v)", err, genErr)
				}
				cert, err = tls.LoadX509KeyPair(certFile, keyFile)
				if err != nil {
					return nil, fmt.Errorf("load generated cert: %w", err)
				}
			} else {
				return nil, fmt.Errorf("load cert: %w", err)
			}
		} else {
			if genErr := generateSelfSigned(certFile, keyFile); genErr != nil {
				return nil, fmt.Errorf("generate cert: %w", genErr)
			}
			cert, err = tls.LoadX509KeyPair(certFile, keyFile)
			if err != nil {
				return nil, fmt.Errorf("load generated cert: %w", err)
			}
		}
	}
	return &tls.Config{Certificates: []tls.Certificate{cert}}, nil
}

func generateSelfSigned(certFile, keyFile string) error {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return err
	}
	template := x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: "ssh-vpn", Organization: []string{"ssh-vpn"}},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(10 * 365 * 24 * time.Hour),
		KeyUsage:              x509.KeyUsageKeyEncipherment | x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, &template, &template, &key.PublicKey, key)
	if err != nil {
		return err
	}
	certOut, err := os.OpenFile(certFile, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	defer certOut.Close()
	if err := pem.Encode(certOut, &pem.Block{Type: "CERTIFICATE", Bytes: der}); err != nil {
		return err
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return err
	}
	keyOut, err := os.OpenFile(keyFile, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	defer keyOut.Close()
	return pem.Encode(keyOut, &pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
}
