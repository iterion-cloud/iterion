package main

import (
	"testing"
	"time"

	"github.com/spf13/cobra"
)

func TestRunnerACPRequiresExplicitPlacementAndAllowance(t *testing.T) {
	for _, args := range [][]string{
		nil,
		{"--acp-kubernetes-namespace=acp"},
		{"--acp-kubernetes-image=local:tag", "--acp-max-calls=1"},
		{"--acp-kubernetes-namespace=acp", "--acp-max-calls=1"},
		{"--acp-kubernetes-namespace=acp", "--acp-kubernetes-image=local:tag", "--acp-max-calls=1", "--acp-docker-image=local:tag"},
		{"--acp-max-calls=3"}, {"--acp-docker-image=local:tag"}, {"--acp-docker-image=local:tag", "--acp-max-calls=3"}, {"--acp-docker-image=invalid", "--acp-max-calls=-1"}} {
		cmd := &cobra.Command{}
		var options runnerACPOptions
		options.flags(cmd)
		if err := cmd.ParseFlags(args); err != nil {
			t.Fatal(err)
		}
		if options.kubernetes.Lifetime != 15*time.Minute || options.docker.ControlTimeout != 30*time.Second || options.docker.MaxRequestBytes != 16<<20 || options.responseBytes != 16<<20 {
			t.Fatal("unexpected placement limits")
		}
		host, err := options.host(t.Context())
		if host != nil || (err != nil) != (len(args) > 0) {
			t.Fatal("an incomplete configuration enabled the launcher or passed silently")
		}
	}
}
