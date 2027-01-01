package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"

	"github.com/sheathedsharp/option-berth/engine/internal/blueprint"
	"github.com/sheathedsharp/option-berth/engine/internal/buildinfo"
	"github.com/sheathedsharp/option-berth/engine/internal/git"
	"github.com/sheathedsharp/option-berth/engine/internal/groups"
	"github.com/sheathedsharp/option-berth/engine/internal/runtimesvc"
	"github.com/sheathedsharp/option-berth/engine/internal/runtimesvc/client"
	"github.com/sheathedsharp/option-berth/engine/internal/runtimesvc/rpc"
	"github.com/sheathedsharp/option-berth/engine/internal/store"
	"github.com/spf13/cobra"
)

func init() {
	bp := &cobra.Command{Use: "blueprint", Short: "Publish and select versioned service declarations for this Git checkout", GroupID: commandGroupOperations}
	show := &cobra.Command{Use: "show", Short: "Read repository head, selected revision and checkout generation", Args: cobra.NoArgs, RunE: runBlueprint}
	export := &cobra.Command{Use: "export", Short: "Write the selected declaration as portable JSON", Args: cobra.NoArgs, RunE: runBlueprint}
	publish := &cobra.Command{Use: "publish <file|->", Short: "Publish a native service declaration without switching any checkout", Args: cobra.ExactArgs(1), RunE: runBlueprint}
	bind := &cobra.Command{Use: "bind <revision>", Short: "Select a revision for this checkout without starting it", Args: cobra.ExactArgs(1), RunE: runBlueprint}
	publish.Flags().Int64("parent", -1, "Expected repository head (0 for the first publication)")
	bind.Flags().Int64("generation", -1, "Expected checkout generation (0 before first binding)")
	for _, c := range []*cobra.Command{show, publish, bind, export} {
		c.Flags().Bool("json", false, "Output as JSON")
		bp.AddCommand(c)
	}
	rootCmd.AddCommand(bp)
}

func blueprintTarget(ctx context.Context, dir string) (rpc.BlueprintTarget, error) {
	id, err := git.IdentifyCheckout(ctx, dir)
	if err != nil {
		return rpc.BlueprintTarget{}, failHint("invalid_params", err.Error(), "run inside a registered Git checkout")
	}
	path, err := filepath.Abs(store.Path())
	if err != nil {
		return rpc.BlueprintTarget{}, err
	}
	return rpc.BlueprintTarget{Worktree: git.Root(dir), Repository: id.Repository, Checkout: id.Checkout, DBPath: path}, nil
}

func readCandidate(root, path string, stdin io.Reader) (string, error) {
	if path != "-" {
		f, err := os.Open(path)
		if err != nil {
			return "", err
		}
		defer f.Close()
		stdin = f
	}
	data, err := io.ReadAll(io.LimitReader(stdin, blueprint.MaxBytes+1))
	if err != nil {
		return "", err
	}
	c, err := blueprint.Compile(root, data)
	if err != nil {
		return "", fail("invalid_config", "%s", err.Error())
	}
	return c.Declaration, nil
}

func readBlueprint(ctx context.Context, t rpc.BlueprintTarget, offline bool) (rpc.BlueprintInfo, error) {
	var out rpc.BlueprintInfo
	if !offline {
		c, err := client.Dial(ctx, client.ClientInfo{Name: "cli", Version: buildinfo.Version})
		if err == nil {
			defer c.Close()
			err = c.Call(ctx, "blueprint.inspect", t, &out)
			return out, cliError(err)
		}
		if !errors.Is(err, client.ErrNotRunning) {
			return out, err
		}
	}
	db, err := store.OpenReadOnly(t.DBPath)
	if os.IsNotExist(err) {
		return out, nil
	}
	if err != nil {
		return out, storageReadError(err)
	}
	defer db.Close()
	out, err = runtimesvc.ReadBlueprint(ctx, db, t)
	return out, cliError(err)
}

func runBlueprint(cmd *cobra.Command, args []string) error {
	ctx := cmd.Context()
	asJSON, _ := cmd.Flags().GetBool("json")
	dir, err := os.Getwd()
	if err != nil {
		return err
	}
	t, err := blueprintTarget(ctx, dir)
	if err != nil {
		return err
	}
	var info rpc.BlueprintInfo
	switch cmd.Name() {
	case "show", "export":
		info, err = readBlueprint(ctx, t, noRuntimeServiceFlag)
		if err != nil {
			return err
		}
		if cmd.Name() == "export" {
			if info.Revision == 0 {
				return failHint("not_found", "no blueprint bound", "run oberth blueprint bind first")
			}
			_, err = fmt.Fprintln(cmd.OutOrStdout(), info.Declaration)
			return err
		}
	case "publish":
		parent, _ := cmd.Flags().GetInt64("parent")
		if parent < 0 {
			return usageError{fmt.Errorf("pass --parent with the current head, or 0 for the first publication")}
		}
		declaration, err := readCandidate(t.Worktree, args[0], cmd.InOrStdin())
		if err != nil {
			return err
		}
		c, err := connectForWrite(ctx)
		if err != nil {
			return err
		}
		defer c.Close()
		var result rpc.BlueprintPublished
		if err := c.Call(ctx, "blueprint.publish", rpc.BlueprintPublishParams{Target: t, Parent: &parent, Declaration: declaration}, &result); err != nil {
			return cliError(err)
		}
		if asJSON {
			return printJSON(result)
		}
		fmt.Printf("Published revision %d. Run oberth blueprint show to check the binding.\n", result.Revision)
		return nil
	case "bind":
		generation, _ := cmd.Flags().GetInt64("generation")
		revision, parseErr := strconv.ParseInt(args[0], 10, 64)
		if parseErr != nil || revision <= 0 || generation < 0 {
			return usageError{fmt.Errorf("pass a positive revision and --generation from oberth blueprint show")}
		}
		c, err := connectForWrite(ctx)
		if err != nil {
			return err
		}
		defer c.Close()
		if err := c.Call(ctx, "blueprint.bind", rpc.BlueprintPin{Target: t, Generation: &generation, Revision: revision}, &info); err != nil {
			return cliError(err)
		}
	}
	info.Declaration = ""
	if asJSON {
		return printJSON(info)
	}
	fmt.Printf("Repository head %d · checkout revision %d · generation %d\n", info.Head, info.Revision, info.Generation)
	return nil
}

func blueprintStart(ctx context.Context, c *client.Client, dir string, p *rpc.GroupsStartParams) (*groups.Config, error) {
	if !hasCapability(c.Hello(), rpc.CapabilityBlueprint) {
		return nil, failHint("invalid_params", "the active Runtime Service does not support blueprints", "upgrade and restart the Runtime Service")
	}
	target, err := blueprintTarget(ctx, dir)
	if err != nil {
		return nil, err
	}
	var info rpc.BlueprintInfo
	if err := c.Call(ctx, "blueprint.inspect", target, &info); err != nil {
		return nil, cliError(err)
	}
	if info.Revision == 0 {
		return nil, failHint("not_found", "no blueprint bound to this checkout", "run oberth blueprint show and oberth blueprint bind")
	}
	p.Blueprint = &rpc.BlueprintPin{Target: target, Revision: info.Revision, Generation: &info.Generation}
	return runtimesvc.BlueprintConfig(target, info)
}
