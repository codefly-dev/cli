package add

import (
	"context"
	"errors"
	"fmt"

	"github.com/codefly-dev/cli/pkg/cli/models"
)

// Override existing agent
var override bool

// Begin command in interactive mode
var interactive bool

// confirmed asks the question and reports the answer. A prompt that could not
// be shown at all — no terminal, as in CI, a script or an agent's shell — is an
// error naming the flag that answers it. It used to be read as "no": the
// command printed that it had heard, created nothing and exited 0, which a
// caller could only tell from success by looking for what was not there.
func confirmed(ctx context.Context, question string) (bool, error) {
	answer, err := models.ConfirmE(ctx, question, true)
	if err == nil || errors.Is(err, models.ErrPromptCancelled) {
		return answer, nil
	}
	return false, fmt.Errorf("cannot ask %q: %w; pass --yes to confirm without a prompt", question, err)
}
