package sourceworkspace

// This package's tests start race-built processes and wait for them; those
// processes do not sleep the race runtime's second when they exit.
import _ "github.com/codefly-dev/cli/internal/testrace"
