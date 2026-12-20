// Package isolated places a single ACP decision outside both the launcher
// and the tool workspace. A placement must supply a private, disposable
// guest. Only the ACP and loopback exchange cross its standard streams.
package isolated

import (
	"context"
	"io"

	"github.com/iterion-cloud/iterion/internal/acpbridge"
	"github.com/iterion-cloud/iterion/pkg/backend/acp"
)

type startGuest func(context.Context) (io.ReadWriteCloser, error)

func sandbox(pair acp.Pair, limit int64, start startGuest, release func()) acp.Sandbox {
	if limit == 0 {
		limit = 16 << 20
	}
	l := acpbridge.Launch{CLI: pair.CLI.Name, CLIVersion: pair.CLI.Version, Adapter: pair.Adapter.Name, AdapterVersion: pair.Adapter.Version, MaxRequestBytes: limit}
	return acp.Sandbox{Node: acpbridge.Node, Adapter: l.Script(), CLI: l.Binary(), Work: acpbridge.Work, Home: acpbridge.Home, Temp: acpbridge.Temp,
		Gateway: "http://" + acpbridge.Address, MaxRequestBytes: limit, Release: release,
		Start: func(ctx context.Context, p acp.Program) (io.ReadWriteCloser, error) {
			if p.Path != acpbridge.Node || len(p.Args) != 1 || p.Args[0] != l.Script() || p.Dir != acpbridge.Work || p.Handler == nil {
				return nil, acp.ErrUnsupported
			}
			stream, err := start(ctx)
			if err != nil {
				if stream != nil {
					_ = stream.Close()
				}
				return nil, err
			}
			if stream == nil {
				return nil, acp.ErrUnsupported
			}
			launch := l
			launch.Env, launch.Config = p.Env, p.Config
			return acpbridge.Attach(ctx, stream, launch, p.Handler)
		},
	}
}
