package main

import (
	"crypto/ed25519"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"fmt"
	"os"
	"strings"

	"golang.org/x/crypto/ssh"
)

// PrivKey wraps an Ed25519 private key.
type PrivKey struct {
	key ed25519.PrivateKey
}

// LoadKey loads an OpenSSH-format or PKCS8 Ed25519 private key.
func LoadKey(path string) (PrivKey, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return PrivKey{}, err
	}
	s := string(data)
	switch {
	case strings.Contains(s, "OPENSSH PRIVATE KEY"):
		key, err := ssh.ParseRawPrivateKey(data)
		if err != nil {
			return PrivKey{}, fmt.Errorf("ssh parse: %w", err)
		}
		switch k := key.(type) {
		case ed25519.PrivateKey:
			return PrivKey{key: k}, nil
		case *ed25519.PrivateKey:
			return PrivKey{key: *k}, nil
		default:
			return PrivKey{}, fmt.Errorf("key type %T, want ed25519", key)
		}
	case strings.Contains(s, "PRIVATE KEY"):
		block, _ := pem.Decode(data)
		if block == nil {
			return PrivKey{}, fmt.Errorf("no PEM block in %s", path)
		}
		key, err := x509.ParsePKCS8PrivateKey(block.Bytes)
		if err != nil {
			return PrivKey{}, fmt.Errorf("pkcs8 parse: %w", err)
		}
		ed, ok := key.(ed25519.PrivateKey)
		if !ok {
			return PrivKey{}, fmt.Errorf("key type %T, want ed25519", key)
		}
		return PrivKey{key: ed}, nil
	default:
		return PrivKey{}, fmt.Errorf("unrecognized key format in %s", path)
	}
}

// Sign produces a raw Ed25519 signature over msg.
func (p PrivKey) Sign(msg []byte) []byte {
	return ed25519.Sign(p.key, msg)
}

func b64(b []byte) string {
	return base64.StdEncoding.EncodeToString(b)
}
