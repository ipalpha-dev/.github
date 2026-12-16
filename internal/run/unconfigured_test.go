package run

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ipalpha-dev/tooling/internal/catalog"
	"github.com/ipalpha-dev/tooling/internal/ports"
	"github.com/ipalpha-dev/tooling/internal/workspace"
)

// With sample data off, Services Kids API needs SERVICES_KIDS_PROJECT_ID; ./run reports it instead of crash-looping.
func TestServicesKidsAPINotStartedWithoutProjectWhenSeedOff(t *testing.T) {
	repo, _ := catalog.Get("services-kids-api")
	cases := []struct {
		env  []string
		want string
	}{
		{[]string{"SEED_DATA=", "SERVICES_KIDS_PROJECT_ID="}, "SERVICES_KIDS_PROJECT_ID"},
		{[]string{"SERVICES_KIDS_PROJECT_ID= "}, "SERVICES_KIDS_PROJECT_ID"},
		{[]string{"SEED_DATA=true", "SERVICES_KIDS_PROJECT_ID="}, ""},
		{[]string{"SEED_DATA=", "SERVICES_KIDS_PROJECT_ID=p1"}, ""},
	}
	root := t.TempDir()
	dir := repo.Path(root)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	manifest := filepath.Join(dir, "package.json")
	packageJSON := []byte(`{}`)
	if err := os.WriteFile(manifest, packageJSON, 0o600); err != nil {
		t.Fatal(err)
	}
	settings := workspace.NewSettings()
	w := &workspace.Workspace{Root: root, Settings: settings}
	plan := ports.Plan{Actual: catalog.DefaultPorts()}
	session := &Session{W: w, Plan: plan}
	controller := Controller{S: session}
	rw := ports.NewRewriter(plan)
	spec := serviceSpec(w, repo, plan, rw)
	proc := NewProc(spec)
	file := filepath.Join(dir, ".env")
	for _, c := range cases {
		text := strings.Join(c.env, "\n")
		contents := []byte(text)
		if err := os.WriteFile(file, contents, 0o600); err != nil {
			t.Fatal(err)
		}
		missing := controller.reloadService(proc)
		if (missing == "") != (c.want == "") || !strings.Contains(missing, c.want) {
			t.Fatalf("%v: got %q, want %q", c.env, missing, c.want)
		}
	}
	other, _ := catalog.Get("projects-api")
	if got := unconfiguredKey(other, nil); got != "" {
		t.Fatalf("projects-api: %q", got)
	}
}
