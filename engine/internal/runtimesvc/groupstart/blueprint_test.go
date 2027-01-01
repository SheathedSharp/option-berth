package groupstart

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sheathedsharp/option-berth/engine/internal/git"
	"github.com/sheathedsharp/option-berth/engine/internal/runtimesvc/rpc"
)

func TestBlueprintStart(t *testing.T) {
	h := newHarness(t)
	initRepo := exec.Command("git", "init", "-q")
	initRepo.Dir = h.dir
	if err := initRepo.Run(); err != nil {
		t.Fatal(err)
	}
	id, err := git.IdentifyCheckout(h.ctx, h.dir)
	if err != nil {
		t.Fatal(err)
	}
	target := rpc.BlueprintTarget{Worktree: h.dir, Repository: id.Repository, Checkout: id.Checkout, DBPath: h.dbPath}
	var zero, one int64 = 0, 1
	const src = `services:
  - name: api
    cmd: ./run
    prepare: ./prepare
    port: auto
    env:
      TOKEN: ${secret:SAMPLE_KEY}
`
	var published rpc.BlueprintPublished
	publish := rpc.BlueprintPublishParams{Target: target, Parent: &zero, Declaration: strings.Replace(src, "${secret:SAMPLE_KEY}", "synthetic-plaintext", 1)}
	if err := h.call("blueprint.publish", publish, &published); rpcCode(err) != "invalid_config" || strings.Contains(err.Error(), "synthetic-plaintext") {
		t.Fatalf("invalid publication: %v", err)
	}
	publish.Declaration = src
	if err := h.call("blueprint.publish", publish, &published); err != nil || published.Revision != 1 {
		t.Fatalf("first publication: %+v %v", published, err)
	}
	pin := rpc.BlueprintPin{Target: target, Revision: 1, Generation: &zero}
	var info rpc.BlueprintInfo
	if err := h.call("blueprint.bind", pin, &info); err != nil || info.Generation != 1 {
		t.Fatalf("first binding: %+v %v", info, err)
	}
	if err := h.call("blueprint.bind", pin, &info); rpcCode(err) != "conflict" {
		t.Fatalf("stale binding: %v", err)
	}
	if err := h.call("blueprint.publish", publish, &published); rpcCode(err) != "conflict" {
		t.Fatalf("stale parent: %v", err)
	}
	publish.Parent = &one
	if err := h.call("blueprint.publish", publish, &published); err != nil || published.Revision != 2 {
		t.Fatalf("second publication: %+v %v", published, err)
	}
	if err := h.call("blueprint.inspect", target, &info); err != nil || info.Head != 2 || info.Revision != 1 || !strings.Contains(info.Declaration, "${secret:SAMPLE_KEY}") {
		t.Fatalf("publication moved binding: %+v %v", info, err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for name, script := range map[string]string{
		"prepare": "touch prepared",
		"run":     fmt.Sprintf("[ \"$TOKEN\" = 'literal-${port}' ] || exit 4\nexec %q", exe),
	} {
		if err := os.WriteFile(filepath.Join(h.dir, name), []byte("#!/bin/sh\n"+script+"\n"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	p := rpc.GroupsStartParams{Blueprint: &pin}
	if err := h.startError(p); rpcCode(err) != "conflict" {
		t.Fatalf("stale start: %v", err)
	}
	pin.Generation = &one
	if err := h.startError(p); rpcCode(err) != "invalid_config" || !strings.Contains(err.Error(), "SAMPLE_KEY") {
		t.Fatalf("missing secret: %v", err)
	}
	if _, err := os.Stat(filepath.Join(h.dir, "prepared")); !os.IsNotExist(err) {
		t.Fatalf("prepare ran: %v", err)
	}
	p.Env = map[string]string{"SAMPLE_KEY": "literal-${port}", envListen: "1"}
	chunks, end := h.startChunks(p)
	if !containsString(end.Started, "api") {
		t.Fatalf("start: %+v", end)
	}
	h.waitForLog(chunkFor(t, chunks, "api").LogPath, "listening on")
	_, end = h.startChunks(p)
	if !containsString(end.Skipped, "api") {
		t.Fatalf("repeat: %+v", end)
	}
	pin.Revision = 2
	if err := h.call("blueprint.bind", pin, &info); err != nil {
		t.Fatal(err)
	}
	pin.Generation = &info.Generation
	stream, _ := h.open(p)
	defer stream.Close()
	select {
	case result := <-stream.End():
		if rpcCode(result.Err) != "conflict" {
			t.Fatalf("reused prior generation: %v", result.Err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("no reply after rebind")
	}
}
