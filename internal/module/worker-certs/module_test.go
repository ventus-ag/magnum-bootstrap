package workercerts

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"testing"
	"time"

	magnumapi "github.com/ventus-ag/magnum-bootstrap/internal/magnum"
)

type testCA struct {
	cert *x509.Certificate
	pem  []byte
	key  *rsa.PrivateKey
}

func newCA(t *testing.T) testCA {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: "kubernetes"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		KeyUsage: x509.KeyUsageCertSign, BasicConstraintsValid: true, IsCA: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, _ := x509.ParseCertificate(der)
	return testCA{cert: cert, pem: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), key: key}
}

func (ca testCA) sign(t *testing.T, path string) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.CreateCertificate(rand.Reader, &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: "leaf"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
	}, ca.cert, &key.PublicKey, ca.key)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o444); err != nil {
		t.Fatal(err)
	}
}

// Magnum swaps the CA in Barbican when a rotation is triggered. A nightly run
// that broke a leaf chain in between must not install that CA: on the smoke
// e2e (2026-12-14) it cut the worker off and wedged the rotation it awaited.
func TestRotationInFlight(t *testing.T) {
	specs := []magnumapi.CertSpec{{Name: "kubelet"}, {Name: "proxy"}, {Name: "node-manager"}}
	live, next, foreign := newCA(t), newCA(t), newCA(t)

	for _, tc := range []struct {
		name   string
		bundle []byte
		leaves map[string]testCA
		want   bool
	}{
		{"rotation triggered, node still on its CA", live.pem,
			map[string]testCA{"kubelet": live, "proxy": live, "node-manager": foreign}, true},
		{"Barbican CA already in the bundle", append(append([]byte{}, next.pem...), live.pem...),
			map[string]testCA{"kubelet": live, "proxy": live}, false},
		{"client swapped ca.crt, leaves canonical", foreign.pem,
			map[string]testCA{"kubelet": next, "proxy": next}, false},
		{"node half on the new CA", live.pem,
			map[string]testCA{"kubelet": live, "proxy": next}, false},
		{"nothing chains anywhere", foreign.pem,
			map[string]testCA{"kubelet": live, "proxy": live}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			caPath := filepath.Join(dir, "ca.crt")
			if err := os.WriteFile(caPath, tc.bundle, 0o444); err != nil {
				t.Fatal(err)
			}
			for name, ca := range tc.leaves {
				ca.sign(t, filepath.Join(dir, name+".crt"))
			}
			if got := rotationInFlight(caPath, next.pem, dir, specs); got != tc.want {
				t.Errorf("rotationInFlight = %v, want %v", got, tc.want)
			}
		})
	}
}
