package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/Masterminds/semver"
	"github.com/codefly-dev/cli/pkg/cli/yamledit"
	"github.com/codefly-dev/cli/pkg/composition"
	"github.com/codefly-dev/core/resources"
	"github.com/codefly-dev/core/shared"
	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"
)

func newUpdatePinsCommand() *cobra.Command {
	var preview bool
	cmd := &cobra.Command{
		Use:     "pins",
		Short:   "Update this workspace's module, solution and workspace pins",
		Long:    "Compare composition pins with their sources, using the same currency check as doctor workspace. Move commit pins to the default branch tip and exact release pins to the newest stable release. Keep exact, unexpired pin-holds. A stale version range needs its owner's compatibility decision. Report inherited pins in their declaring workspace. Only the current workspace manifest is edited.",
		Example: "  codefly update pins --dry-run\n  codefly update pins\n  codefly doctor workspace --require-current-pins",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			dir, err := resources.FindUp[resources.Workspace](cmd.Context())
			if err != nil {
				return err
			}
			if dir == nil {
				return fmt.Errorf("no %s found above the current directory", resources.WorkspaceConfigurationName)
			}
			return updatePins(cmd.Context(), *dir, preview, cmd.OutOrStdout())
		},
	}
	cmd.Flags().BoolVar(&preview, "dry-run", false, "Show the pin changes without writing the workspace manifest")
	return cmd
}

func updatePins(ctx context.Context, dir string, preview bool, out io.Writer) error {
	file := filepath.Join(dir, resources.WorkspaceConfigurationName)
	info, err := os.Lstat(file)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%s must be a regular workspace manifest", file)
	}
	original, err := os.ReadFile(file)
	if err != nil {
		return err
	}

	changes, err := planPinUpdates(ctx, dir, out)
	if err != nil {
		return err
	}
	if len(changes) == 0 {
		fmt.Fprintln(out, "No directly owned pins to update.")
		return nil
	}
	updated, err := editPinFields(original, changes)
	if err != nil {
		return err
	}
	if preview {
		return nil
	}
	lock := filepath.Join(dir, resources.CodeflyDir(), "update-pins.lock")
	return composition.WithFileLockContext(ctx, lock, strictCurrencyTimeout, func() error {
		current, err := os.ReadFile(file)
		if err != nil {
			return err
		}
		if !bytes.Equal(current, original) {
			return fmt.Errorf("%s changed while resolving pins; rerun the update", file)
		}
		return shared.WriteFileAtomic(ctx, file, updated, info.Mode().Perm())
	})
}

func planPinUpdates(ctx context.Context, dir string, out io.Writer) (map[pinField]string, error) {
	var report workspaceReadinessReport
	ws := checkWorkspace(ctx, &workspaceReadinessOptions{dir: dir}, &report)
	if ws == nil {
		return nil, errors.New(report.Checks[0].Message)
	}

	pins, names := currencyPins(ws, "")
	holds, err := loadPinHolds(dir)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	usable := ownPinHolds(ws, holds, names, now, &report)
	inherited := inheritedPinHolds(ws, &report)
	for _, d := range report.Checks {
		if d.Status == checkStatusFail {
			return nil, errors.New(d.Message)
		}
		if d.Status == checkStatusWarn {
			fmt.Fprintln(out, d.Message)
		}
	}

	ctx, cancel := context.WithTimeout(ctx, strictCurrencyTimeout)
	defer cancel()
	heads, failures := currencySourceHeads(ctx, pinSources(pins))
	if len(failures) > 0 {
		var errs []error
		for _, source := range sortedKeys(failures) {
			errs = append(errs, fmt.Errorf("%s: %w", source, failures[source]))
		}
		return nil, fmt.Errorf("could not verify pin currency: %w", errors.Join(errs...))
	}
	resolutions, err := composition.LoadModuleResolutionsContext(ctx, dir)
	if err != nil {
		return nil, err
	}

	changes := make(map[pinField]string)
	var decisions []error
	for _, p := range pins {
		inheritedHold, _ := matchingInheritedHold(inherited, &p, now)
		next, err := planOnePin(ctx, &p, heads[p.source], resolutions[p.name], holds, usable, inheritedHold, out)
		if err != nil {
			decisions = append(decisions, err)
		}
		if next != "" {
			changes[pinField{p.section, p.name, p.source, p.version}] = next
		}
	}
	if err := errors.Join(decisions...); err != nil {
		return nil, err
	}
	return changes, nil
}

func planOnePin(ctx context.Context, p *currencyPin, head *composition.SourceHead, resolution composition.WorkspaceResolution, holds []pinHold, usable []bool, inherited *pinHold, out io.Writer) (string, error) {
	verdict := judgePin(ctx, p, head)
	if verdict.current {
		return "", nil
	}
	if detail, bad := composition.UnresolvablePin(p.version, head.Tags); bad && p.declaredBy == "" {
		return "", fmt.Errorf("%s: %s", p.label, detail)
	}
	if hold, _ := matchingHold(holds, usable, p); hold != nil {
		fmt.Fprintf(out, "%s: held at %s until %s (%s)\n", p.label, p.version, hold.Until, hold.Reason)
		return "", nil
	}
	if inherited != nil {
		fmt.Fprintf(out, "%s: held at %s until %s by workspace %s (%s)\n", p.label, p.version, inherited.Until, inherited.from, inherited.Reason)
		return "", nil
	}
	if p.declaredBy != "" {
		fmt.Fprintf(out, "%s: %s; update in workspace %s\n", p, verdict.detail, p.declaredBy)
		return "", nil
	}
	gitTag := p.section == workspaceImportsSection || resolution == composition.WorkspaceResolutionGit
	next, err := updatedPin(p, head, gitTag)
	if err != nil {
		return "", fmt.Errorf("%s: %w", p.label, err)
	}
	fmt.Fprintf(out, "%s (%s): %s -> %s\n", p.label, p.source, p.version, next)
	return next, nil
}

func updatedPin(p *currencyPin, head *composition.SourceHead, gitTag bool) (string, error) {
	if composition.IsCommitPin(p.version) {
		return head.Tip, nil
	}
	if _, err := semver.NewVersion(p.version); err != nil {
		return "", fmt.Errorf("selector %q needs an explicit release or range decision", p.version)
	}
	next := composition.NewestRelease(head.Tags)
	v, err := semver.NewVersion(next)
	if err != nil || v.Prerelease() != "" {
		return "", fmt.Errorf("%s publishes no stable release", p.source)
	}
	if gitTag && !slices.Contains(head.Tags, "v"+next) {
		return "", fmt.Errorf("%s has no git tag v%s for this selection", p.source, next)
	}
	if strings.HasPrefix(p.version, "v") {
		return "v" + next, nil
	}
	return next, nil
}

type pinField struct{ section, name, source, old string }

// Apply edits in reverse document order so offsets remain valid for flow-style
// collections as well as block YAML. Refuse indirect values and YAML anchors:
// changing an anchor would also change the value wherever its alias is used.
func editPinFields(original []byte, changes map[pinField]string) ([]byte, error) {
	_, root, err := yamledit.Document(original)
	if err != nil {
		return nil, err
	}
	lines := strings.Split(string(original), "\n")
	count := 0
	for i := len(root.Content) - 2; i >= 0; i -= 2 {
		section := root.Content[i].Value
		if section != workspaceImportsSection && section != "modules" && section != "solutions" {
			continue
		}
		items := root.Content[i+1].Content
		for j := len(items) - 1; j >= 0; j-- {
			entry := items[j]
			name, source, version := yamledit.MapValue(entry, "name"), yamledit.MapValue(entry, "source"), yamledit.MapValue(entry, "version")
			if name == nil || source == nil || version == nil {
				continue
			}
			next, ok := changes[pinField{section, name.Value, source.Value, strings.TrimSpace(version.Value)}]
			if !ok {
				continue
			}
			if version.Kind != yaml.ScalarNode || version.Anchor != "" || entry.Anchor != "" || root.Content[i+1].Anchor != "" {
				return nil, fmt.Errorf("%s.%s needs an explicit, unanchored version", section, name.Value)
			}
			line, err := replacePinToken(lines[version.Line-1], version, next)
			if err != nil {
				return nil, fmt.Errorf("%s.%s: %w", section, name.Value, err)
			}
			lines[version.Line-1] = line
			count++
		}
	}
	if count != len(changes) {
		return nil, fmt.Errorf("could not match every pin to a directly authored version field")
	}
	return []byte(strings.Join(lines, "\n")), nil
}

func replacePinToken(src string, version *yaml.Node, next string) (string, error) {
	// yaml.v3 columns count Unicode code points. Keep all surrounding
	// text, including quotes, whitespace and trailing comments.
	line := []rune(src)
	at := version.Column - 1
	token := version.Value
	replacement := next
	switch version.Style {
	case yaml.SingleQuotedStyle:
		token = "'" + token + "'"
		replacement = "'" + next + "'"
	case yaml.DoubleQuotedStyle:
		token = "\"" + token + "\""
		replacement = "\"" + next + "\""
	case 0:
	default:
		return "", fmt.Errorf("expected a single-line version scalar")
	}
	if at < 0 || at > len(line) || !strings.HasPrefix(string(line[at:]), token) {
		return "", fmt.Errorf("cannot locate literal version %q", token)
	}
	return string(line[:at]) + replacement + strings.TrimPrefix(string(line[at:]), token), nil
}
