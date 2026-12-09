package docker

import (
	"fmt"
	"os"
	"strings"
)

// proxyStartEnvFile keeps the run's egress token out of both the runtime
// client's argv and its environment. The latter configures the client's own
// HTTP transport, so a workload proxy must never be placed there. Start owns
// this 0600 file through the create/retry phase and removes it on every
// return path; docker/podman read it before the container is created.
func proxyStartEnvFile(endpoint string) (string, error) {
	pairs := make([][2]string, 0, len(proxyEnvNames))
	for _, name := range proxyEnvNames {
		pairs = append(pairs, [2]string{name, endpoint})
	}
	return privateStartEnvFile(pairs)
}

// privateStartEnv reports whether a spec env name rides Start's private env
// file instead of the argv: git's configuration through the environment
// (GIT_CONFIG_COUNT / GIT_CONFIG_KEY_<n> / GIT_CONFIG_VALUE_<n>) carries
// `http.<url>.extraHeader` values — the run's git gateway bearer among them
// — and a `docker run` argv is readable by every user of the host through
// /proc/<pid>/cmdline for the life of the create.
func privateStartEnv(name string) bool {
	return name == "GIT_CONFIG_COUNT" || strings.HasPrefix(name, "GIT_CONFIG_KEY_") || strings.HasPrefix(name, "GIT_CONFIG_VALUE_")
}

// privateStartEnvFile writes pairs to a 0600 env file docker/podman read at
// create time (`--env-file`), never the argv nor the client's environment.
// A value an env file cannot carry on one line is refused.
func privateStartEnvFile(pairs [][2]string) (string, error) {
	for _, kv := range pairs {
		if err := validateEnvVar(kv[0], kv[1]); err != nil {
			return "", err
		}
	}
	f, err := os.CreateTemp("", "iterion-start-env-*")
	if err != nil {
		return "", fmt.Errorf("docker: create private start environment: %w", err)
	}
	path := f.Name()
	complete := false
	defer func() {
		_ = f.Close()
		if !complete {
			_ = os.Remove(path)
		}
	}()
	for _, kv := range pairs {
		if _, err := fmt.Fprintf(f, "%s=%s\n", kv[0], kv[1]); err != nil {
			return "", fmt.Errorf("docker: write private start environment: %w", err)
		}
	}
	if err := f.Close(); err != nil {
		return "", fmt.Errorf("docker: close private start environment: %w", err)
	}
	complete = true
	return path, nil
}
