package app

import (
	"os"
	"path/filepath"
	"testing"
)

func TestNewNode(t *testing.T) {
	dir := t.TempDir()
	stateFile := filepath.Join(dir, "reconciler-state.json")
	caCert := filepath.Join(dir, "ca.crt")

	if !newNode(stateFile, caCert) {
		t.Fatal("a node with no state and no CA is new")
	}
	if err := os.WriteFile(caCert, []byte("ca"), 0o644); err != nil {
		t.Fatal(err)
	}
	if newNode(stateFile, caCert) {
		t.Fatal("a legacy node with a CA but no reconciler state must still rotate")
	}
	if err := os.Remove(caCert); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(stateFile, []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	if newNode(stateFile, caCert) {
		t.Fatal("a node the reconciler already ran on is not new")
	}
}

func TestPreviousKubeTag(t *testing.T) {
	dir := t.TempDir()
	runState := filepath.Join(dir, "reconciler-run.json")
	kubelet := filepath.Join(dir, "kubelet.service")

	if got := previousKubeTag("", runState, kubelet); got != "" {
		t.Fatalf("fresh node: got %q, want none", got)
	}
	if err := os.WriteFile(kubelet, []byte("[Unit]"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := previousKubeTag("", runState, kubelet); got != adoptedKubeTag {
		t.Fatalf("bash-era node: got %q, want %q", got, adoptedKubeTag)
	}
	if got := previousKubeTag("v1.36.2", runState, kubelet); got != "v1.36.2" {
		t.Fatalf("converged node: got %q, want its last tag", got)
	}
	if err := os.WriteFile(runState, []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	// A failed first run wrote the unit but never a state: not adopted.
	if got := previousKubeTag("", runState, kubelet); got != "" {
		t.Fatalf("node the reconciler ran on: got %q, want none", got)
	}
}
