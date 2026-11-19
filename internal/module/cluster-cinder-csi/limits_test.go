package clustercindercsi

import (
	"encoding/base64"
	"strings"
	"testing"

	"github.com/ventus-ag/magnum-bootstrap/internal/config"
)

func TestNodeLocalLimits(t *testing.T) {
	for version, want := range map[string]bool{
		"v1.24.17": false, "v1.31.6": false, "v1.32.2": false,
		"v1.33.13": true, "v1.35.6": true, "v1.36.2": true,
	} {
		if got := NodeLocalLimits(version); got != want {
			t.Errorf("NodeLocalLimits(%s) = %v, want %v", version, got, want)
		}
	}
}

func TestFallbackVolumeLimit(t *testing.T) {
	worker := config.Config{}
	if got := fallbackVolumeLimit(worker); got != 24 {
		t.Fatalf("worker fallback = %d, want 24", got)
	}
	master := config.Config{Master: &config.MasterConfig{EtcdVolumeSize: 10}}
	if got := fallbackVolumeLimit(master); got != 23 {
		t.Fatalf("master with etcd volume fallback = %d, want 23", got)
	}
}

func TestCloudConfWithLimit(t *testing.T) {
	got := cloudConfWithLimit("[Global]\nca-file=/x", 24)
	want := "[Global]\nca-file=/x\n[BlockStorage]\nnode-volume-attach-limit=24\n"
	if got != want {
		t.Fatalf("cloudConfWithLimit = %q, want %q", got, want)
	}
	if !secretHasLimit(base64.StdEncoding.EncodeToString([]byte(got)), 24) {
		t.Fatal("secretHasLimit must find the rendered limit")
	}
	if secretHasLimit(base64.StdEncoding.EncodeToString([]byte(got)), 2) {
		t.Fatal("secretHasLimit must not match a prefix of another value")
	}
	if secretHasLimit("not-base64!", 24) {
		t.Fatal("invalid base64 must not match")
	}
}

func TestStaleCSINodes(t *testing.T) {
	list := `{"items":[
	 {"metadata":{"name":"ok"},"spec":{"drivers":[{"name":"cinder.csi.openstack.org","allocatable":{"count":24}}]}},
	 {"metadata":{"name":"old"},"spec":{"drivers":[{"name":"cinder.csi.openstack.org","allocatable":{"count":256}}]}},
	 {"metadata":{"name":"unset"},"spec":{"drivers":[{"name":"cinder.csi.openstack.org"}]}},
	 {"metadata":{"name":"manila-only"},"spec":{"drivers":[{"name":"manila.csi.openstack.org","allocatable":{"count":1}}]}}]}`
	stale, err := staleCSINodes([]byte(list), 24)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(stale, ",") != "old,unset" {
		t.Fatalf("stale = %v, want [old unset]", stale)
	}
	if _, err := staleCSINodes([]byte("{"), 24); err == nil {
		t.Fatal("invalid JSON must error")
	}
}

func TestNodePluginStale(t *testing.T) {
	for _, tc := range []struct {
		name, doc string
		want      bool
	}{
		{"not found", "", false},
		{"driver not registered", `{"spec":{"drivers":[]}}`, false},
		{"publishes limit", `{"spec":{"drivers":[{"name":"cinder.csi.openstack.org","allocatable":{"count":40}}]}}`, false},
		{"publishes other limit", `{"spec":{"drivers":[{"name":"cinder.csi.openstack.org","allocatable":{"count":24}}]}}`, true},
		{"publishes nothing", `{"spec":{"drivers":[{"name":"cinder.csi.openstack.org"}]}}`, true},
	} {
		got, err := NodePluginStale([]byte(tc.doc), 40)
		if err != nil || got != tc.want {
			t.Errorf("%s: NodePluginStale = %v, %v; want %v", tc.name, got, err, tc.want)
		}
	}
	if _, err := NodePluginStale([]byte("{"), 40); err == nil {
		t.Fatal("invalid JSON must error")
	}
}
