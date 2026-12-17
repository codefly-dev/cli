package build

import (
	"encoding/json"
	"fmt"
	"path"
	"path/filepath"

	"github.com/codefly-dev/cli/cmd/common"
	"github.com/codefly-dev/cli/pkg/orchestration"
	runnableops "github.com/codefly-dev/cli/pkg/runnable"
	"github.com/codefly-dev/core/resources"
	"github.com/distribution/reference"
	"github.com/spf13/cobra"
	"google.golang.org/protobuf/encoding/protojson"
)

var runnableOutput, runnableRepository string
var runnableJSON bool

var RunnableCmd = &cobra.Command{
	Use:   "runnable <name>",
	Short: "Build a Runnable archive or local image through its agent",
	Long: `Generate and prepare the loaded Runnable through its agent, package an archive
carrying the generated harness, and verify its release descriptor and actual
artifact digest. The output directory must be new; the default build directory is
CLI-owned and is replaced on each build. The name is module/name or an unambiguous
bare name.

The agent owns language tooling and the command that starts the harness. The
archive is what a generated-service binding runs: the harness serves the
contract and is called over the same transport an invocation Job uses. This
command can instead load a local image with --image-repository. It never
pushes an image, installs a binding or invokes a task. Build-time
service prerequisites and internal library preparation are not yet supported.`,
	Example: "  codefly build runnable word-count\n  codefly build runnable backend/word-count --output=/tmp/word-count-build --json\n  codefly build runnable backend/word-count --image-repository=local",
	Args:    cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		ctx, done := common.NewContext()
		defer done()
		ctx, stop := common.SignalContext(ctx)
		defer stop()
		workspace, err := common.LoadWorkspace(ctx)
		if err != nil {
			return err
		}
		r, err := workspace.FindRunnableByName(ctx, args[0])
		if err != nil {
			return err
		}
		var image string
		if cmd.Flags().Changed("image-repository") {
			if runnableRepository == "" {
				return fmt.Errorf("image repository required")
			}
			image = (&resources.DockerImage{Repository: runnableRepository, Name: path.Join(r.Module(), r.Name), Tag: r.Version}).FullName()
			if _, err = reference.ParseNormalizedNamed(image); err != nil {
				return fmt.Errorf("invalid Runnable image name: %w", err)
			}
		}
		output := runnableOutput
		if output == "" {
			// The default lives in a directory the CLI owns, and its path is
			// fixed by module/name/version, so a rebuild replaces it rather
			// than stranding the edit/rebuild loop on a one-shot path. An
			// explicit --output is the user's directory and must still be new.
			if output, err = runnableops.DefaultOutput(workspace, r); err != nil {
				return err
			}
			if err = runnableops.ResetOutput(workspace, output); err != nil {
				return err
			}
		}
		output, err = filepath.Abs(output)
		if err != nil {
			return err
		}
		if image != "" {
			plan, imageErr := runnableops.ImagePlan(ctx, workspace, r, output, runnableRepository, cmd.ErrOrStderr())
			if imageErr != nil {
				return imageErr
			}
			id, imageErr := orchestration.LoadRunnableImage(ctx, output, image, plan, cmd.ErrOrStderr())
			if imageErr != nil {
				return imageErr
			}
			if runnableJSON {
				return json.NewEncoder(cmd.OutOrStdout()).Encode(map[string]string{"image": image, "local_image_id": id, "plan_digest": plan.GetDigest()})
			}
			_, imageErr = fmt.Fprintf(cmd.OutOrStdout(), "Loaded %s\nLocal image ID: %s\n", image, id)
			return imageErr
		}
		pkg, err := runnableops.Build(ctx, workspace, r, output, cmd.ErrOrStderr())
		if err != nil {
			return err
		}
		if runnableJSON {
			encoded, marshalErr := protojson.MarshalOptions{Indent: "  ", UseProtoNames: true}.Marshal(pkg)
			if marshalErr != nil {
				return marshalErr
			}
			_, err = fmt.Fprintln(cmd.OutOrStdout(), string(encoded))
			return err
		}
		_, err = fmt.Fprintf(cmd.OutOrStdout(), "Built Runnable %s/%s@%s\nPackage: %s\nDigest: %s\n", r.Module(), r.Name, r.Version, filepath.Join(output, "artifacts", runnableops.PackageFile), pkg.GetDigest())
		return err
	},
}

func init() {
	RunnableCmd.Flags().StringVar(&runnableRepository, "image-repository", "", "Build and load a local image under REPOSITORY/module/name:version (no push)")
	RunnableCmd.Flags().StringVar(&runnableOutput, "output", "", "New build directory (default: .codefly/build/runnables/module/name/version, replaced on each build)")
	RunnableCmd.Flags().BoolVar(&runnableJSON, "json", false, "Emit the package descriptor or local image identity as JSON")
}
