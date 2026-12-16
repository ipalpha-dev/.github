package run

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/ipalpha-dev/tooling/internal/catalog"
	"github.com/ipalpha-dev/tooling/internal/envfile"
	"github.com/ipalpha-dev/tooling/internal/ports"
	"github.com/ipalpha-dev/tooling/internal/workspace"
)

func TestDriveWebappSignInEnvUsesAssignedPortAndKeepsOverrides(t *testing.T) {
	root := t.TempDir()
	for _, path := range []string{"core/auth-api", "core/drive-webapp", ".ipalpha"} {
		if err := os.MkdirAll(filepath.Join(root, path), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	w, err := workspace.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	repo, _ := catalog.Get("drive-webapp")
	plan := ports.Plan{Actual: map[string]int{"drive-webapp": 5216}, Preferred: map[string]int{"drive-webapp": 5116}}
	dir := repo.Path(root)
	manifest := filepath.Join(dir, "package.json")
	contents := []byte(`{"name":"drive-webapp"}`)
	if err := os.WriteFile(manifest, contents, 0o600); err != nil {
		t.Fatal(err)
	}
	rw := ports.NewRewriter(plan)
	spec := serviceSpec(w, repo, plan, rw)
	proc := NewProc(spec)
	initial := joinLines(spec.Env)
	p := envfile.Parse(initial)
	if p["VITE_DRIVE_CLIENT_ID"] != "drive-web" || p["VITE_DRIVE_ENTRY_POINT"] != "church" || p["VITE_DRIVE_CALLBACK_URI"] != "http://localhost:5216/auth/callback" {
		t.Fatalf("drive env: %v", p)
	}
	local := filepath.Join(dir, ".env.local")
	overrides := []byte("VITE_DRIVE_CLIENT_ID=mine\n")
	if err := os.WriteFile(local, overrides, 0o600); err != nil {
		t.Fatal(err)
	}
	session := &Session{W: w, Plan: plan}
	controller := Controller{S: session}
	if missing := controller.reloadService(proc); missing != "" {
		t.Fatal(missing)
	}
	updated := joinLines(spec.Env)
	values := envfile.Parse(updated)
	if values["VITE_DRIVE_CLIENT_ID"] != "mine" || values["IPALPHA_WEB_PORT"] != "5216" {
		t.Fatal("local override replaced")
	}
}
