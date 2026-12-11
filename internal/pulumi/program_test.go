package pulumi

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/pulumi/pulumi/sdk/v3/go/common/resource"
	gopulumi "github.com/pulumi/pulumi/sdk/v3/go/pulumi"

	"github.com/ventus-ag/magnum-bootstrap/internal/config"
	"github.com/ventus-ag/magnum-bootstrap/internal/moduleapi"
	"github.com/ventus-ag/magnum-bootstrap/internal/plan"
)

func TestBuildMetadataCarriesAppliedCARotationID(t *testing.T) {
	cfg := config.Config{Trigger: config.TriggerConfig{CARotationID: "rot-1", AppliedCARotationID: "rot-1"}}
	md := BuildMetadata(cfg, plan.Plan{}, "up", false, "/etc/sysconfig/heat-params")
	if md.AppliedCARotationID != "rot-1" {
		t.Fatalf("AppliedCARotationID = %q; the in-program reload would lose it and every module would see ca-rotate", md.AppliedCARotationID)
	}
	if md.Operation != config.OperationCreate.String() {
		t.Fatalf("operation = %q, want create", md.Operation)
	}
}

type releaseRecorder struct {
	mu       sync.Mutex
	releases []string
}

func (m *releaseRecorder) NewResource(args gopulumi.MockResourceArgs) (string, resource.PropertyMap, error) {
	if strings.Contains(args.TypeToken, "helm.sh/v3:Release") {
		m.mu.Lock()
		m.releases = append(m.releases, args.Name)
		m.mu.Unlock()
	}
	return args.Name + "_id", args.Inputs, nil
}

func (m *releaseRecorder) Call(args gopulumi.MockCallArgs) (resource.PropertyMap, error) {
	return args.Args, nil
}

// A --target run registers every phase and runs one, and Pulumi deletes a
// targeted resource the program left out. So which CNI release master-0
// registers cannot hang on cluster-cilium's Run() having run in this process:
// a targeted run would uninstall the flannel of a cluster still on it.
func TestTargetedRunRegistersTheNetworkTheClusterIsOn(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		return path
	}
	heatParams := write("heat-params",
		"NODEGROUP_ROLE=master\nINSTANCE_NAME=c-master-0\nNUMBER_OF_MASTERS=1\nKUBE_TAG=v1.34.9\nNETWORK_DRIVER=cilium\n")
	prevAdopted := config.AdoptedDriverFile
	config.AdoptedDriverFile = filepath.Join(dir, "network-driver")
	t.Cleanup(func() { config.AdoptedDriverFile = prevAdopted })

	registered := func() []string {
		t.Helper()
		recorder := &releaseRecorder{}
		// Neither CNI phase is the target: nothing runs, nothing reaches the host.
		registerOnly := plan.Plan{Phases: []plan.Phase{{ID: "cluster-cilium", SkipRun: true}, {ID: "cluster-flannel", SkipRun: true}}}
		program := BuildProgram(context.Background(), heatParams, registerOnly,
			ProgramMetadata{ProjectName: "magnum-bootstrap", StackName: "node-c-master-0"},
			moduleapi.Request{}, NewRunAccumulator(), 1)
		if err := gopulumi.RunErr(program, gopulumi.WithMocks("magnum-bootstrap", "node-c-master-0", recorder)); err != nil {
			t.Fatal(err)
		}
		return recorder.releases
	}

	if got := registered(); len(got) != 1 || !strings.Contains(got[0], "cluster-flannel") {
		t.Errorf("releases of a cluster Cilium has not taken over = %v, want flannel only", got)
	}
	write("network-driver", "cilium\n")
	if got := registered(); len(got) != 1 || !strings.Contains(got[0], "cluster-cilium") {
		t.Errorf("releases of a cluster committed to Cilium = %v, want Cilium only", got)
	}
}
