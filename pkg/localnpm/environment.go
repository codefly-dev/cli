package localnpm

import "strings"

// BuildEnvironment is what a native frontend build sees of this process:
// what finds and runs npm and reaches its registry, and nothing a bundler
// would bake into the remote (an ASSET_PREFIX left in the shell), as the
// containerized build sees nothing at all.
func BuildEnvironment(environ []string) []string {
	var kept []string
	for _, entry := range environ {
		name, _, _ := strings.Cut(entry, "=")
		switch {
		case name == "PATH", name == "HOME", name == "USER", name == "LOGNAME", name == "TMPDIR", name == "LANG", name == "LC_ALL",
			name == "NODE_EXTRA_CA_CERTS", name == "SSL_CERT_FILE",
			// The registry credential. A solution's page depends on the
			// @codefly-dev kits, which are published to GitHub Packages, so
			// the .npmrc beside it reads ${NODE_AUTH_TOKEN} — and an
			// allow-list that drops it makes that file impossible to satisfy:
			// the install fails "401 Unauthorized ... unauthenticated" no
			// matter what the operator exports, with nothing saying the CLI
			// removed it. It is the one secret an npm install is supposed to
			// carry, and npm_config_* above can already carry the same
			// credential by another spelling.
			name == "NODE_AUTH_TOKEN",
			strings.EqualFold(name, "HTTP_PROXY"), strings.EqualFold(name, "HTTPS_PROXY"), strings.EqualFold(name, "NO_PROXY"),
			strings.HasPrefix(strings.ToLower(name), "npm_config_"):
			kept = append(kept, entry)
		}
	}
	return kept
}
