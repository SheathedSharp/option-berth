package groups

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v6"

	"github.com/sheathedsharp/option-berth/engine/internal/paths"
	"github.com/sheathedsharp/option-berth/engine/internal/state"
)

func TestGroupsFromPortsOnly(t *testing.T) {
	f := newFixture(t)
	idx := NewIndex()
	idx.Observe(f.repoSub)

	ports := Resolve([]state.Port{
		nativePort(8123, f.repoSub),
		nativePort(8124, f.repo),
		nativePort(3000, ""),
	}, NoRuns{}, idx)
	if len(ports) != 3 {
		t.Fatalf("Resolve returned %d ports, want 3", len(ports))
	}

	requireOneGroup(t, Groups(ports, idx), state.Group{
		Name: "option-berth", Repo: "option-berth",
		Identity: WorktreeToken(f.repo), Source: state.SourceAuto,
		RootDir: &f.repo, Status: "running", Members: []int{8123, 8124},
		Services: []state.Service{}, Machine: []state.MachineRef{},
	})
	if WorktreeTokenFor(f.repoSub) != WorktreeToken(f.repo) {
		t.Errorf("a nested path has a different token than the checkout root")
	}
}

// A machine reference is rendered against what the whole scan sees, not against
// the group's own members: the port a project depends on belongs to the
// machine's tier, so no member of this group holds it.
func TestGroupsRenderMachineReferences(t *testing.T) {
	f, index, rows := machineReferenceWorld(t)
	config := filepath.Join(f.repo, ConfigName)
	requireOneGroup(t, Groups(rows, index), state.Group{
		Name: "option-berth", Repo: "option-berth",
		Identity: WorktreeToken(f.repo), Source: state.SourceFile,
		RootDir: &f.repo, ConfigPath: &config, Status: "running",
		Members:  []int{8123},
		Services: []state.Service{},
		Machine: []state.MachineRef{
			{Name: "mysql", Port: 3306, Listening: true, ListeningKnown: true},
			{Name: "ghost", Port: 9999, Listening: false, ListeningKnown: true},
		},
	})
}

// A narrow table (the Darwin lsof fallback) cannot see other users' sockets.
// A port it did show stays a fact; a missing one is unknown, not absent.
func TestMachineReferencesPublishUnknownUnderANarrowTable(t *testing.T) {
	f, index, rows := machineReferenceWorld(t)
	config := filepath.Join(f.repo, ConfigName)
	requireOneGroup(t, GroupsWith(rows, index, NoRuns{}, true), state.Group{
		Name: "option-berth", Repo: "option-berth",
		Identity: WorktreeToken(f.repo), Source: state.SourceFile,
		RootDir: &f.repo, ConfigPath: &config, Status: "running",
		Members:  []int{8123},
		Services: []state.Service{},
		Machine: []state.MachineRef{
			{Name: "mysql", Port: 3306, Listening: true, ListeningKnown: true},
			{Name: "ghost", Port: 9999, Listening: false, ListeningKnown: false},
		},
	})
}

func TestGroupsStatusFromServices(t *testing.T) {
	f := newFixture(t)
	writeFile(t, filepath.Join(f.repo, ConfigName),
		"name: option-berth\nservices:\n  - name: api\n    port: 8000\n  - name: web\n    port: 5173\n  - name: worker\n")
	config := filepath.Join(f.repo, ConfigName)
	apiHash := "83e7evap76l8mgm1uui40qv6387a8cbfieiaeiu8k1ql7696qitg"
	webHash := "e3hr8249vm80p51bph2fn45bl5ll5u7j72ti7e3gk8dsnludrlb0"
	workerHash := "qebi5bgj4l1b94b9nnd6330hrsntb3kvplijkhqle2ctmpeqvf70"

	cases := []struct {
		name             string
		listening        []state.Port
		status           string
		members          []int
		running          int
		api, web, worker state.Service
	}{
		{
			name: "nothing running", status: "stopped", members: []int{},
			api:    publishedService("api", intPtr(8000), nil, nil, apiHash, false, nil),
			web:    publishedService("web", intPtr(5173), nil, nil, webHash, false, nil),
			worker: publishedService("worker", nil, nil, nil, workerHash, false, nil),
		},
		{
			name: "one of three", listening: []state.Port{nativePort(8000, f.repo)},
			status: "partial", members: []int{8000}, running: 1,
			api: observedHolder(
				publishedService("api", intPtr(8000), nil, nil, apiHash, true, intPtr(8000)),
				"option-berth", 8000, "", f.repo, "127.0.0.1"),
			web:    publishedService("web", intPtr(5173), nil, nil, webHash, false, nil),
			worker: publishedService("worker", nil, nil, nil, workerHash, false, nil),
		},
		{
			name: "all three, the last matched by name",
			listening: []state.Port{
				nativePort(8000, f.repo), nativePort(5173, f.repo),
				{Port: 9000, Cwd: f.repo, DisplayName: "worker"},
			},
			status: "running", members: []int{5173, 8000, 9000}, running: 3,
			api: observedHolder(
				publishedService("api", intPtr(8000), nil, nil, apiHash, true, intPtr(8000)),
				"option-berth", 8000, "", f.repo, "127.0.0.1"),
			web: observedHolder(
				publishedService("web", intPtr(5173), nil, nil, webHash, true, intPtr(5173)),
				"option-berth", 5173, "", f.repo, "127.0.0.1"),
			worker: observedHolder(
				publishedService("worker", nil, nil, nil, workerHash, true, intPtr(9000)),
				"option-berth", 9000, "worker", f.repo, ""),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			idx := NewIndex()
			idx.Observe(f.repo)
			requireOneGroup(t, Groups(Resolve(tc.listening, NoRuns{}, idx), idx), state.Group{
				Name: "option-berth", Repo: "option-berth",
				Identity: WorktreeToken(f.repo), Source: state.SourceFile,
				RootDir: &f.repo, ConfigPath: &config, Status: tc.status,
				Members: tc.members, Services: []state.Service{tc.api, tc.web, tc.worker},
				Machine: []state.MachineRef{}, RunningServices: tc.running,
			})
		})
	}
}

func TestGroupsJoinConfiguredHealthToService(t *testing.T) {
	f := newFixture(t)
	writeFile(t, filepath.Join(f.repo, ConfigName),
		"name: option-berth\nservices:\n  - name: api\n    port: 8000\n    health: /healthz\n")
	index := NewIndex()
	index.Observe(f.repo)
	health := &state.Health{Status: state.HealthFail, Code: 503, Reason: "unhealthy", Configured: true}
	row := nativePort(8000, f.repo)
	row.Health = health
	config := filepath.Join(f.repo, ConfigName)
	svc := publishedService("api", intPtr(8000), optional("/healthz"), nil, "iqnjbtiqi5vusnemrfqcdfndktndm5npl9kvn68rnujtp9r9e8m0", true, intPtr(8000))
	svc = observedHolder(svc, "option-berth", 8000, "", f.repo, "127.0.0.1")
	svc.HealthStatus = health
	requireOneGroup(t, Groups(Resolve([]state.Port{row}, NoRuns{}, index), index), state.Group{
		Name: "option-berth", Repo: "option-berth",
		Identity: WorktreeToken(f.repo), Source: state.SourceFile,
		RootDir: &f.repo, ConfigPath: &config, Status: "running",
		Members: []int{8000}, Services: []state.Service{svc},
		Machine: []state.MachineRef{}, RunningServices: 1,
	})
}

// TestGroupsValidateAgainstTheSchema keeps the group builder inside the
// published contract: whatever `oberth groups --json` prints must satisfy the
// checked-in Group definition.
func TestGroupsValidateAgainstTheSchema(t *testing.T) {
	f := newFixture(t)
	writeFile(t, filepath.Join(f.repo, ConfigName),
		"name: option-berth\nservices:\n  - name: api\n    port: 8000\n    health: /health\n    depends_on: [db]\n  - name: db\n    port: 5432\n")
	index := NewIndex()
	index.Observe(f.repo)
	pp := Resolve([]state.Port{nativePort(8000, f.repo), nativePort(3000, "")}, NoRuns{}, index)
	if len(pp) != 2 {
		t.Fatalf("Resolve returned %d ports, want 2", len(pp))
	}
	config := filepath.Join(f.repo, ConfigName)
	got := Groups(pp, index)
	requireOneGroup(t, got, state.Group{
		Name: "option-berth", Repo: "option-berth",
		Identity: WorktreeToken(f.repo), Source: state.SourceFile,
		RootDir: &f.repo, ConfigPath: &config, Status: "partial",
		Members: []int{8000},
		Services: []state.Service{
			observedHolder(
				publishedService("api", intPtr(8000), optional("/health"), []string{"db"}, "b57bgg60uerbopdku284qf6cumljqlc48dklv0dp6f412l3t63mg", true, intPtr(8000)),
				"option-berth", 8000, "", f.repo, "127.0.0.1"),
			publishedService("db", intPtr(5432), nil, nil, "5ugkq8sl6mnho9sn89fp8u0puk65va4d6gp06i36p80pplunht2g", false, nil),
		},
		Machine: []state.MachineRef{}, RunningServices: 1,
	})

	sch := compileDefinition(t, "Group")
	for _, g := range got {
		if err := sch.Validate(roundTrip(t, g)); err != nil {
			t.Errorf("group %s does not validate:\n%v", g.Name, err)
		}
	}
}

func machineReferenceWorld(t *testing.T) (fixture, *Index, []state.Port) {
	t.Helper()
	f := newFixture(t)
	writeFile(t, filepath.Join(f.repo, ConfigName), `name: option-berth
machine:
  - name: mysql
    port: 3306
  - name: ghost
    port: 9999
`)
	index := NewIndex()
	index.Observe(f.repo)
	rows := Resolve([]state.Port{
		{Port: 3306},
		nativePort(8123, f.repo),
	}, NoRuns{}, index)
	return f, index, rows
}

func publishedService(name string, port *int, health *string, depends []string, hash string, running bool, actual *int) state.Service {
	if depends == nil {
		depends = []string{}
	}
	return state.Service{
		Name: name, PrepareInputs: []string{}, ReadyTimeout: "30s",
		Port: port, Health: health, ManifestHash: optional(hash),
		DependsOn: depends, Running: running, PortActual: actual,
		LogPath: optional(filepath.Join(paths.Logs(), "option-berth", name+".log")),
	}
}

// observedHolder is the row fact a running service carries when the listener
// that made it running is not a run option-berth owns: the scan saw a process
// on the port and no managed run of this worktree accounts for it.
func observedHolder(svc state.Service, group string, port int, command, cwd, bindAddress string) state.Service {
	svc.PortHolder = &state.PortHolder{
		Port: port, BindAddress: bindAddress, Command: command, Cwd: cwd,
		Kind: state.PortHolderListener, Group: group,
	}
	return svc
}

func requireOneGroup(t *testing.T, got []state.Group, want state.Group) {
	t.Helper()
	if len(got) != 1 {
		t.Fatalf("groups = %+v, want one", got)
	}
	if !reflect.DeepEqual(got[0], want) {
		t.Errorf("group = %#v, want %#v", got[0], want)
	}
}

func compileDefinition(t *testing.T, name string) *jsonschema.Schema {
	t.Helper()
	schemaPath := filepath.Join("..", "..", "docs", "schema", "protocol.schema.json")
	file, openErr := os.Open(schemaPath)
	if openErr != nil {
		t.Fatalf("%v (run `go generate ./...`)", openErr)
	}
	defer file.Close()
	document, parseErr := jsonschema.UnmarshalJSON(file)
	if parseErr != nil {
		t.Fatalf("protocol.schema.json: %v", parseErr)
	}
	compiler := jsonschema.NewCompiler()
	if addErr := compiler.AddResource("protocol.schema.json", document); addErr != nil {
		t.Fatalf("add protocol.schema.json: %v", addErr)
	}
	sch, compileErr := compiler.Compile("protocol.schema.json#/definitions/" + name)
	if compileErr != nil {
		t.Fatalf("compile %s: %v", name, compileErr)
	}
	return sch
}
