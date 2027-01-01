package runtimesvc

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"

	"github.com/sheathedsharp/option-berth/engine/internal/blueprint"
	"github.com/sheathedsharp/option-berth/engine/internal/git"
	"github.com/sheathedsharp/option-berth/engine/internal/groups"
	"github.com/sheathedsharp/option-berth/engine/internal/runtimesvc/rpc"
	"github.com/sheathedsharp/option-berth/engine/internal/store"
)

func init() {
	RegisterCapability(rpc.CapabilityBlueprint)
	RegisterHandler("blueprint.inspect", handleBlueprintInspect)
	RegisterHandler("blueprint.publish", handleBlueprintPublish)
	RegisterHandler("blueprint.bind", handleBlueprintBind)
}

func blueprintError(err error) error {
	if errors.Is(err, store.ErrBlueprintConflict) || errors.Is(err, store.ErrBindingConflict) {
		return rpc.NewError(rpc.CodeConflict, err.Error(), "inspect the current checkout with oberth blueprint show")
	}
	return rpc.NewError(rpc.CodeInvalidConfig, err.Error(), "check the declaration and checkout with oberth blueprint show")
}

func checkBlueprintStore(db *store.Store, t rpc.BlueprintTarget) error {
	if db == nil {
		return errNoStore()
	}
	if !filepath.IsAbs(t.Worktree) || git.Root(t.Worktree) != t.Worktree || !filepath.IsAbs(t.DBPath) {
		return rpc.NewError(rpc.CodeInvalidParams, "blueprint requires the canonical checkout root and an absolute database path", "run inside a Git worktree")
	}
	selected, err := os.Stat(t.DBPath)
	actual, dbErr := os.Stat(db.DBPath())
	if err != nil || dbErr != nil || !os.SameFile(selected, actual) {
		return rpc.NewError(rpc.CodeInvalidParams, "blueprint storage does not match the active Runtime Service", "select the owner of BERTH_DB")
	}
	return nil
}

func checkBlueprintTarget(ctx context.Context, db *store.Store, t rpc.BlueprintTarget) error {
	if err := checkBlueprintStore(db, t); err != nil {
		return err
	}
	id, err := git.IdentifyCheckout(ctx, t.Worktree)
	if err != nil {
		return blueprintError(err)
	}
	if id.Repository != t.Repository || id.Checkout != t.Checkout {
		return blueprintError(store.ErrBindingConflict)
	}
	return nil
}

func handleBlueprintInspect(ctx context.Context, req *Request) (any, error) {
	var p rpc.BlueprintTarget
	if err := req.Bind(&p); err != nil {
		return nil, err
	}
	return ReadBlueprint(ctx, req.HostContext.Store, p)
}

// ReadBlueprint is shared by the Runtime Service and offline CLI. Recompile
// before exposing persisted bytes, including rows written by older versions.
func ReadBlueprint(ctx context.Context, db *store.Store, t rpc.BlueprintTarget) (rpc.BlueprintInfo, error) {
	out, err := readSelection(ctx, db, t)
	if err == nil && out.Revision != 0 {
		_, err = verifiedDeclaration(t.Worktree, out.Declaration)
	}
	if err != nil {
		return rpc.BlueprintInfo{}, err
	}
	return out, nil
}

func readSelection(ctx context.Context, db *store.Store, t rpc.BlueprintTarget) (rpc.BlueprintInfo, error) {
	var out rpc.BlueprintInfo
	if err := checkBlueprintStore(db, t); err != nil {
		return out, err
	}
	selection, err := blueprint.Inspect(ctx, db, t.Worktree)
	if err != nil {
		return out, storeError("reading blueprint binding", err)
	}
	pin, r := selection.Binding, selection.Declaration
	if pin.Repository != t.Repository || pin.Checkout != t.Checkout {
		return out, blueprintError(store.ErrBindingConflict)
	}
	head, _, err := db.LatestBlueprint(ctx, t.Repository)
	if err != nil {
		return out, storeError("reading latest blueprint", err)
	}
	out.Head = head.Revision
	out.Revision, out.Generation, out.SpecHash, out.Declaration = pin.Revision, pin.Generation, r.SpecHash, r.Declaration
	return out, nil
}

func handleBlueprintPublish(ctx context.Context, req *Request) (any, error) {
	var p rpc.BlueprintPublishParams
	if err := req.Bind(&p); err != nil {
		return nil, err
	}
	if p.Parent == nil || *p.Parent < 0 {
		return nil, rpc.NewError(rpc.CodeInvalidParams, "missing or negative parent revision", "pass 0 for the first publication")
	}
	db := req.HostContext.Store
	if err := checkBlueprintTarget(ctx, db, p.Target); err != nil {
		return nil, err
	}
	c, err := blueprint.Compile(p.Target.Worktree, []byte(p.Declaration))
	if err != nil {
		return nil, blueprintError(err)
	}
	r, err := db.PublishBlueprint(ctx, p.Target.Repository, *p.Parent, "native", c.Declaration)
	if err != nil {
		return nil, blueprintError(err)
	}
	return rpc.BlueprintPublished{Revision: r.Revision, SpecHash: r.SpecHash}, nil
}

func handleBlueprintBind(ctx context.Context, req *Request) (any, error) {
	var p rpc.BlueprintPin
	if err := req.Bind(&p); err != nil {
		return nil, err
	}
	if p.Generation == nil || *p.Generation < 0 || p.Revision <= 0 {
		return nil, rpc.NewError(rpc.CodeInvalidParams, "invalid binding", "supply a positive revision and the observed generation")
	}
	rt := req.HostContext
	release, err := rt.AcquireGroup(ctx, BlueprintLock(p.Target))
	if err != nil {
		return nil, err
	}
	defer release()
	db := rt.Store
	if err := checkBlueprintTarget(ctx, db, p.Target); err != nil {
		return nil, err
	}
	expected, err := db.BlueprintBinding(ctx, p.Target.Repository, p.Target.Checkout)
	if err != nil {
		return nil, storeError("reading blueprint binding", err)
	}
	if expected.Generation != *p.Generation {
		return nil, blueprintError(store.ErrBindingConflict)
	}
	r, ok, err := db.BlueprintAt(ctx, expected.Repository, p.Revision)
	if err != nil {
		return nil, storeError("reading blueprint revision", err)
	}
	if !ok {
		return nil, rpc.NewError(rpc.CodeNotFound, "blueprint revision not found", "check the repository and revision")
	}
	if _, err := verifiedDeclaration(p.Target.Worktree, r.Declaration); err != nil {
		return nil, err
	}
	if _, err := blueprint.Bind(ctx, db, p.Target.Worktree, expected, p.Revision); err != nil {
		return nil, blueprintError(err)
	}
	return ReadBlueprint(ctx, db, p.Target)
}

// BlueprintLock serializes binding changes with starts for the same checkout.
func BlueprintLock(t rpc.BlueprintTarget) string { return "blueprint/" + t.Checkout }

func BoundConfig(ctx context.Context, rt *HostContext, p rpc.BlueprintPin) (*groups.Config, error) {
	info, err := readSelection(ctx, rt.Store, p.Target)
	if err != nil {
		return nil, err
	}
	if p.Generation == nil || info.Generation == 0 || info.Revision != p.Revision || info.Generation != *p.Generation {
		return nil, blueprintError(store.ErrBindingConflict)
	}
	return BlueprintConfig(p.Target, info)
}

func verifiedDeclaration(root, declaration string) (*groups.Config, error) {
	c, err := blueprint.Compile(root, []byte(declaration))
	if err != nil || c.Declaration != declaration {
		return nil, rpc.NewError(rpc.CodeInvalidConfig, "blueprint cannot be reproduced", "publish a new validated declaration")
	}
	return c.Config, nil
}

// BlueprintConfig gives the existing run and wait paths a common origin.
// It names no file. Even a rebind A -> B -> A must distinguish the old run.
func BlueprintConfig(t rpc.BlueprintTarget, info rpc.BlueprintInfo) (*groups.Config, error) {
	cfg, err := verifiedDeclaration(t.Worktree, info.Declaration)
	if err != nil {
		return nil, err
	}
	cfg.Path = BlueprintOrigin(t, info)
	return cfg, nil
}

// BlueprintOrigin is shared by launch and inspection. Only the complete
// origin can establish equality, including checkout identity and spec.
func BlueprintOrigin(t rpc.BlueprintTarget, info rpc.BlueprintInfo) string {
	id := sha256.Sum256([]byte(t.Repository + "/" + t.Checkout + "/" + info.SpecHash))
	return filepath.Join(t.Worktree, fmt.Sprintf(".oberth-blueprint-%x-r%d-g%d", id[:16], info.Revision, info.Generation))
}

var blueprintOriginName = regexp.MustCompile(`^\.oberth-blueprint-[0-9a-f]{32}-r([1-9][0-9]*)-g([1-9][0-9]*)$`)

// BlueprintVersions decodes the two display numbers, not an ownership proof.
func BlueprintVersions(path string) (int64, int64, bool) {
	m := blueprintOriginName.FindStringSubmatch(filepath.Base(path))
	if m == nil || !filepath.IsAbs(path) {
		return 0, 0, false
	}
	r, errR := strconv.ParseInt(m[1], 10, 64)
	g, errG := strconv.ParseInt(m[2], 10, 64)
	if errR != nil || errG != nil {
		return 0, 0, false
	}
	return r, g, true
}
