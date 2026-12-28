package berth

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sheathedsharp/option-berth/engine/internal/docker"
)

func TestCoWMaterializerShieldsTrackedSQLiteAndCheckpointsCleanly(t *testing.T) {
	isolateBerthEnv(t)
	repo := t.TempDir()
	runGit := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", repo}, args...)...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
		}
		return string(out)
	}
	runGit("init")
	runGit("config", "user.email", "test@example.com")
	runGit("config", "user.name", "Test")

	dbPath := filepath.Join(repo, "data", "dev.db")
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dbPath, []byte("seed-rows-v0"), 0o644); err != nil {
		t.Fatal(err)
	}
	compose := `
services:
  api:
    image: node:20
    ports:
      - "8080:8080"
    volumes:
      - ./data/dev.db:/app/dev.db
`
	if err := os.WriteFile(filepath.Join(repo, "docker-compose.yml"), []byte(compose), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", ".")
	runGit("commit", "-m", "init with tracked sqlite")

	origCfg := composeConfigRunner
	origUp := composeUpFn
	origDown := composeDownFn
	t.Cleanup(func() {
		composeConfigRunner = origCfg
		composeUpFn = origUp
		composeDownFn = origDown
	})
	composeConfigRunner = func(context.Context, string, string) ([]byte, error) { return nil, os.ErrNotExist }

	var writtenCompose string
	composeUpFn = func(_ context.Context, project, workdir, composeFile string, _ []string, _ bool) ([]byte, error) {
		writtenCompose = composeFile
		return []byte("ok"), nil
	}
	composeDownFn = func(context.Context, string, string, string, bool) ([]byte, error) { return []byte("ok"), nil }

	stubObservation(t, []docker.ObservedContainer{
		{Name: "api-1", ComposeService: "api", ComposeWorkingDir: repo, State: "running", Ports: []int{8080}},
	}, nil, nil, nil)

	up, err := Apply(context.Background(), ApplyRequest{
		WorktreeRoot: repo,
		Action:       ActionUp,
		Wait:         false,
	})
	if err != nil || !up.OK {
		t.Fatalf("Apply(up) failed: %v %+v", err, up)
	}
	rec, ok, _ := LoadRecord(up.WorktreeID)
	if !ok || len(rec.ShieldRedirects) != 1 {
		t.Fatalf("expected 1 tracked SQLite shield redirect, got %+v", rec)
	}
	var shieldDst string
	for _, dst := range rec.ShieldRedirects {
		shieldDst = dst
	}
	// Virtualized compose must bind-mount the shielded copy, not the repo file.
	rawCompose, _ := os.ReadFile(writtenCompose)
	if !strings.Contains(string(rawCompose), shieldDst) {
		t.Fatalf("expected virtualized compose to mount shielded copy %q, got:\n%s", shieldDst, string(rawCompose))
	}

	// Simulate app writing to the shielded SQLite file -> git status MUST stay 100% clean!
	if err := os.WriteFile(shieldDst, []byte("runtime-mutation-v1"), 0o644); err != nil {
		t.Fatal(err)
	}
	if dirty := strings.TrimSpace(runGit("status", "--porcelain")); dirty != "" {
		t.Fatalf("expected clean git status after writing shielded DB, got:\n%s", dirty)
	}

	// Checkpoint v1, corrupt shielded DB to v2, then Reset to v1!
	if _, err := Apply(context.Background(), ApplyRequest{
		WorktreeRoot:   repo,
		Action:         ActionCheckpoint,
		CheckpointName: "before-migration",
	}); err != nil {
		t.Fatalf("Apply(checkpoint) failed: %v", err)
	}
	if err := os.WriteFile(shieldDst, []byte("bad-migration-v2"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Apply(context.Background(), ApplyRequest{
		WorktreeRoot:   repo,
		Action:         ActionReset,
		CheckpointName: "before-migration",
		Wait:           false,
	}); err != nil {
		t.Fatalf("Apply(reset) failed: %v", err)
	}
	afterReset, _ := os.ReadFile(shieldDst)
	if string(afterReset) != "runtime-mutation-v1" {
		t.Fatalf("expected shielded DB restored to 'runtime-mutation-v1', got %q", string(afterReset))
	}
}

func TestCoWMaterializerIsolatesAndSeedsDockerVolumesFromParent(t *testing.T) {
	isolateBerthEnv(t)
	parentRepo := t.TempDir()
	linkedRepo := t.TempDir()
	compose := `
services:
  db:
    image: postgres:16
    ports:
      - "5432:5432"
    volumes:
      - pgdata:/var/lib/postgresql/data
volumes:
  pgdata:
`
	for _, d := range []string{parentRepo, linkedRepo} {
		if err := os.WriteFile(filepath.Join(d, "docker-compose.yml"), []byte(compose), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	origCfg := composeConfigRunner
	origVolExists := dockerVolumeExistsFn
	origVolCopy := dockerVolumeCopyFn
	origVolRemove := dockerVolumeRemoveFn
	t.Cleanup(func() {
		composeConfigRunner = origCfg
		dockerVolumeExistsFn = origVolExists
		dockerVolumeCopyFn = origVolCopy
		dockerVolumeRemoveFn = origVolRemove
	})
	composeConfigRunner = func(context.Context, string, string) ([]byte, error) { return nil, os.ErrNotExist }

	parentVol := sanitizeComposeIdent(filepath.Base(parentRepo)) + "_pgdata"
	existingVols := map[string]bool{parentVol: true}
	var copiedSrc, copiedDst, removedVol string

	dockerVolumeExistsFn = func(_ context.Context, name string) bool {
		return existingVols[name]
	}
	dockerVolumeCopyFn = func(_ context.Context, src, dst string) error {
		copiedSrc, copiedDst = src, dst
		existingVols[dst] = true
		return nil
	}
	dockerVolumeRemoveFn = func(_ context.Context, name string) error {
		removedVol = name
		delete(existingVols, name)
		return nil
	}

	g, err := Compile(context.Background(), linkedRepo)
	if err != nil {
		t.Fatalf("Compile failed: %v", err)
	}
	mat := NewCoWMaterializer()
	res, err := mat.Materialize(context.Background(), g, map[string]NodeMode{"db": ModeBranch}, parentRepo)
	if err != nil {
		t.Fatalf("Materialize failed: %v", err)
	}
	expectedIso := "berth_" + sanitizeComposeIdent(g.WorktreeID) + "_pgdata"
	if res.VolumeMap["pgdata"] != expectedIso {
		t.Fatalf("expected isolated volume %q, got %+v", expectedIso, res.VolumeMap)
	}
	if copiedSrc != parentVol || copiedDst != expectedIso {
		t.Fatalf("expected parent volume seeded %q -> %q, got %q -> %q", parentVol, expectedIso, copiedSrc, copiedDst)
	}

	// Cleanup with force=true removes ONLY the isolated volume.
	if err := mat.Cleanup(context.Background(), &BerthRecord{
		WorktreeID:      g.WorktreeID,
		Root:            linkedRepo,
		IsolatedVolumes: res.VolumeMap,
	}, true); err != nil {
		t.Fatalf("Cleanup failed: %v", err)
	}
	if removedVol != expectedIso {
		t.Fatalf("expected isolated volume %q removed, got %q", expectedIso, removedVol)
	}
	if !existingVols[parentVol] {
		t.Fatalf("parent volume must never be deleted!")
	}
}
