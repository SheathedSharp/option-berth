package docker

import "testing"

func TestParseEngineEventDecodesComposeLifecycleEvent(t *testing.T) {
	raw := []byte(`{"Action":"die","id":"abc12345","timeNano":1700000000,"Actor":{"ID":"abc12345","Attributes":{"name":"berth-wt1-api-1","image":"myapp:latest","com.docker.compose.service":"api","com.docker.compose.project":"berth-wt1","com.docker.compose.project.working_dir":"/tmp/work/app","exitCode":"137"}}}`)
	ev, ok := ParseEngineEvent(raw)
	if !ok {
		t.Fatal("ParseEngineEvent returned ok=false")
	}
	if ev.Action != "die" || ev.ContainerName != "berth-wt1-api-1" || ev.ComposeService != "api" || ev.ComposeProject != "berth-wt1" || ev.ExitCode != "137" || ev.WorkingDir != "/tmp/work/app" {
		t.Fatalf("unexpected event: %+v", ev)
	}
	if _, ok := ParseEngineEvent([]byte(`not json`)); ok {
		t.Fatal("invalid JSON must return ok=false")
	}
}
