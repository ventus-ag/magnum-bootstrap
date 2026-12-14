package carotation

import (
	"bytes"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	coord "github.com/ventus-ag/magnum-bootstrap/internal/carotation"
	"github.com/ventus-ag/magnum-bootstrap/internal/certutil"
	"github.com/ventus-ag/magnum-bootstrap/internal/config"
)

// fakeMagnum serves a Keystone token, the cluster CA and CSR signing by signer.
func fakeMagnum(t *testing.T, served, signer *testCA, fetches *int) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/auth/tokens":
			w.Header().Set("X-Subject-Token", "token")
			w.WriteHeader(http.StatusCreated)
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/certificates/"):
			*fetches++
			_ = json.NewEncoder(w).Encode(map[string]string{"pem": string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: served.certDER}))})
		case r.Method == http.MethodPost && r.URL.Path == "/certificates":
			var req struct {
				CSR string `json:"csr"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			block, _ := pem.Decode([]byte(req.CSR))
			csr, err := x509.ParseCertificateRequest(block.Bytes)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			der, err := x509.CreateCertificate(rand.Reader, &x509.Certificate{
				SerialNumber: big.NewInt(time.Now().UnixNano()),
				Subject:      csr.Subject,
				NotBefore:    time.Now().Add(-time.Hour),
				NotAfter:     time.Now().Add(24 * time.Hour),
				ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
			}, signer.cert, csr.PublicKey, signer.key)
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]string{"pem": string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func fakeMagnumWorker(url string) config.Config {
	cfg := workerCfg()
	cfg.Shared.AuthURL = url
	cfg.Shared.MagnumURL = url
	cfg.Shared.ClusterUUID = "cluster"
	cfg.Shared.InstanceName = "node-1"
	cfg.Shared.KubeNodeIP = "10.0.0.5"
	return cfg
}

func TestWorkerRotationStagesTheNodeManagerIdentity(t *testing.T) {
	defer coord.SetBaseDir(t.TempDir())()
	ca := newTestCA(t)
	fetches := 0
	srv := fakeMagnum(t, ca, ca, &fetches)

	if err := generateNewMaterial(fakeMagnumWorker(srv.URL), "rot", config.RoleWorker); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"kubelet", "proxy", "node-manager"} {
		leaf, err := os.ReadFile(filepath.Join(coord.NewDir("rot"), name+".crt"))
		if err != nil {
			t.Fatalf("%s not staged: %v", name, err)
		}
		if !certutil.LeafPEMSignedByCAPEM(leaf, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ca.certDER})) {
			t.Errorf("%s not signed by the rotation's CA", name)
		}
	}
}

// A rotation staged by an older binary has no node-manager leaf: the resumed
// run signs only that one and keeps the CA and the leaves already staged.
func TestResumedRotationSignsOnlyTheLeavesItLacks(t *testing.T) {
	defer coord.SetBaseDir(t.TempDir())()
	ca := newTestCA(t)
	newDir := coord.NewDir("rot")
	if err := os.MkdirAll(newDir, 0o700); err != nil {
		t.Fatal(err)
	}
	writeCertPEM(t, filepath.Join(newDir, "ca.crt"), ca.certDER)
	for _, name := range []string{"kubelet", "proxy"} {
		signLeaf(t, ca, filepath.Join(newDir, name+".crt"))
		if err := os.WriteFile(filepath.Join(newDir, name+".key"), []byte("staged key"), 0o440); err != nil {
			t.Fatal(err)
		}
	}
	before, _ := os.ReadFile(filepath.Join(newDir, "kubelet.crt"))
	fetches := 0
	srv := fakeMagnum(t, newTestCA(t), ca, &fetches)

	if err := generateNewMaterial(fakeMagnumWorker(srv.URL), "rot", config.RoleWorker); err != nil {
		t.Fatal(err)
	}
	if fetches != 0 {
		t.Errorf("re-fetched the CA %d times, want the staged one kept", fetches)
	}
	if after, _ := os.ReadFile(filepath.Join(newDir, "kubelet.crt")); !bytes.Equal(before, after) {
		t.Error("re-signed a leaf that was already staged")
	}
	if !nonEmpty(filepath.Join(newDir, "node-manager.crt")) || !nonEmpty(filepath.Join(newDir, "node-manager.key")) {
		t.Error("node-manager not staged")
	}
}

func TestResumedRotationRefusesALeafFromAnotherCA(t *testing.T) {
	defer coord.SetBaseDir(t.TempDir())()
	staged := newTestCA(t)
	newDir := coord.NewDir("rot")
	if err := os.MkdirAll(newDir, 0o700); err != nil {
		t.Fatal(err)
	}
	writeCertPEM(t, filepath.Join(newDir, "ca.crt"), staged.certDER)
	fetches := 0
	next := newTestCA(t)
	srv := fakeMagnum(t, next, next, &fetches)

	err := generateNewMaterial(fakeMagnumWorker(srv.URL), "rot", config.RoleWorker)
	if err == nil || !strings.Contains(err.Error(), "another CA") {
		t.Fatalf("err = %v, want a refusal of leaves from another CA", err)
	}
	if nonEmpty(filepath.Join(newDir, "kubelet.crt")) {
		t.Error("staged a leaf from another CA")
	}
}

func TestHardRotateIgnoresAWorkerWithoutNodeManager(t *testing.T) {
	dir := t.TempDir()
	restore := certDir
	certDir = dir
	defer func() { certDir = restore }()

	ca := newTestCA(t)
	writeCertPEM(t, filepath.Join(dir, "ca.crt"), ca.certDER)
	signLeaf(t, ca, filepath.Join(dir, "kubelet.crt"))
	signLeaf(t, ca, filepath.Join(dir, "proxy.crt"))

	if hard, why := hardRotateRequested(workerCfg()); hard {
		t.Fatalf("a node without the node-manager leaf must rotate normally; got %q", why)
	}
	signLeaf(t, newTestCA(t), filepath.Join(dir, "node-manager.crt"))
	if hard, _ := hardRotateRequested(workerCfg()); !hard {
		t.Fatal("a node-manager leaf off the live CA must request a hard rotate like any leaf")
	}
}
