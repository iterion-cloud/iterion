package main

import (
	"context"
	"errors"
	"math"
	"time"

	"github.com/iterion-cloud/iterion/pkg/backend/acp"
	"github.com/iterion-cloud/iterion/pkg/backend/acp/isolated"
	"github.com/spf13/cobra"
)

// Placement and call allowances belong to the operator. They cannot be
// supplied by a workflow, a repository .env or a queued run.
type runnerACPOptions struct {
	docker        isolated.Docker
	kubernetes    isolated.Kubernetes
	calls         int
	responseBytes int64
	frameBytes    int
}

func (o *runnerACPOptions) flags(cmd *cobra.Command) {
	f := cmd.Flags()
	f.StringVar(&o.docker.Image, "acp-docker-image", "", "local ACP guest image ID (sha256:…) requires --acp-max-calls")
	f.StringVar(&o.kubernetes.Image, "acp-kubernetes-image", "", "in-cluster ACP guest image pinned by digest (requires --acp-kubernetes-namespace and --acp-max-calls)")
	f.StringVar(&o.kubernetes.Namespace, "acp-kubernetes-namespace", "", "dedicated ACP guest namespace with verified default-deny network isolation")
	f.DurationVar(&o.kubernetes.Lifetime, "acp-kubernetes-lifetime", 15*time.Minute, "deadline for one ACP Kubernetes Job in whole seconds")
	f.IntVar(&o.calls, "acp-max-calls", 0, "maximum ACP decisions per tool runner invocation, including subagents (0 disables relay)")
	f.Int64Var(&o.docker.MaxRequestBytes, "acp-request-bytes", 16<<20, "maximum native request bytes per ACP decision")
	f.IntVar(&o.frameBytes, "acp-frame-bytes", 0, "ACP line size limit (0 uses the larger of 16 MiB and the native byte limits)")
	f.Int64Var(&o.responseBytes, "acp-response-bytes", 16<<20, "maximum upstream response bytes per ACP decision")
	f.DurationVar(&o.docker.ControlTimeout, "acp-control-timeout", 30*time.Second, "timeout for one ACP container control operation (0 disables the timeout)")
}

func (o runnerACPOptions) host(ctx context.Context) (*acp.Host, error) {
	if o.docker.Image == "" && o.kubernetes.Image == "" && o.kubernetes.Namespace == "" && o.calls == 0 {
		return nil, nil
	}
	if (o.docker.Image == "") == (o.kubernetes.Image == "") || (o.kubernetes.Image == "") != (o.kubernetes.Namespace == "") || o.calls <= 0 || o.docker.MaxRequestBytes <= 0 || o.responseBytes <= 0 || o.frameBytes < 0 || o.frameBytes == math.MaxInt {
		return nil, errors.New("runner: ACP requires exactly one placement (Docker ID or Kubernetes digest and namespace), positive --acp-max-calls and valid byte limits")
	}
	place := o.docker.Provisioner
	if o.kubernetes.Image != "" {
		o.kubernetes.ControlTimeout = o.docker.ControlTimeout
		o.kubernetes.MaxRequestBytes = o.docker.MaxRequestBytes
		place = o.kubernetes.Provisioner
	}
	provision, err := place(ctx)
	if err != nil {
		return nil, err
	}
	return &acp.Host{Provision: provision, RelayMaxCalls: o.calls, MaxResponseBytes: o.responseBytes, MaxFrameBytes: o.frameBytes}, nil
}
