package main

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/iterion-cloud/iterion/pkg/cli"
	gatewayadmin "github.com/iterion-cloud/iterion/pkg/llmgateway/admin"
	"github.com/iterion-cloud/iterion/pkg/llmgateway/catalog"
	"github.com/iterion-cloud/iterion/pkg/llmgateway/ledger"
)

// remote gateway catalog, rate, provider, model — what the platform decides of the
// providers and of the public models (ADR-196). Each command reads the catalog, and
// writes at the revision it read.

const gatewayCatalogPath = "/api/gateway/catalog"

func gatewayCatalog(cmd *cobra.Command, c *cli.RemoteClient) (v gatewayadmin.GatewayCatalogView, err error) {
	_, err = c.Call(cmd.Context(), "GET", gatewayCatalogPath, nil, &v)
	return v, err
}

// decideGatewayCatalog sends one gesture on the catalog, and shows what is there
// then of what it was on.
func decideGatewayCatalog(cmd *cobra.Command, c *cli.RemoteClient, p *cli.Printer, method, path string, body any, show func(gatewayadmin.GatewayCatalogView)) error {
	var now gatewayadmin.GatewayCatalogView
	raw, err := c.Call(cmd.Context(), method, path, body, &now)
	if err != nil {
		return err
	}
	if p.Format == cli.OutputJSON {
		cli.PrintRemoteJSON(p, raw)
		return nil
	}
	show(now)
	return nil
}

// price writes a price per million tokens.
func price(m *ledger.Micros) string {
	if m == nil {
		return "unknown"
	}
	return euros(*m)
}

func printGatewayProviders(p *cli.Printer, providers []gatewayadmin.GatewayProviderView) {
	var rows [][]string
	for _, one := range providers {
		orgs := strings.Join(one.Orgs, ", ")
		if one.AllOrgs {
			orgs = "all"
		}
		rows = append(rows, []string{one.ID, one.Name, one.BaseURL, "…" + one.KeyLast4, onOff(one.Enabled), orgs})
	}
	p.Table([]string{"PROVIDER", "NAME", "ADDRESS", "KEY", "STATE", "ORGANIZATIONS"}, rows)
}

func printGatewayModels(p *cli.Printer, models []gatewayadmin.GatewayModelView) {
	var rows [][]string
	for _, m := range models {
		certified := "no"
		switch {
		case m.CertifiedAt != nil:
			certified = m.CertifiedAt.Local().Format("2006-01-02")
			if m.Certification != nil && m.Certification.State == catalog.CertificationRuns {
				certified += ", " + m.Certification.State
			}
		case m.Certification != nil:
			certified = m.Certification.State
		}
		rows = append(rows, []string{m.Name, m.Provider + " " + m.Upstream, strconv.Itoa(m.Window), strconv.Itoa(m.MaxOutput),
			price(m.InputPrice), price(m.CachedPrice), price(m.OutputPrice), onOff(m.Enabled), certified, strings.Join(m.Lacks, ", ")})
	}
	p.Table([]string{"MODEL", "SERVED BY", "WINDOW", "OUTPUT", "INPUT /M", "CACHED /M", "OUTPUT /M", "STATE", "CERTIFIED", "LACKS"}, rows)
}

func printGatewayRate(p *cli.Printer, r gatewayadmin.GatewayRateView) {
	if r.At == nil {
		p.KV("Dollars for one euro", "unknown: no model can be turned on")
		return
	}
	p.KV("Dollars for one euro", strings.TrimSuffix(euros(r.USD), " €")+", since "+r.At.Local().Format("2006-01-02"))
}

// printGatewayCertification says how a certification goes, or how it ended.
func printGatewayCertification(p *cli.Printer, m gatewayadmin.GatewayModelView) {
	if m.Uncertifiable != "" {
		p.KV("Cannot be certified", m.Uncertifiable)
	}
	c := m.Certification
	if c == nil {
		return
	}
	least := ""
	if c.State == catalog.CertificationInterrupted { // nobody counted its last calls
		least = "at least "
	}
	p.KV("Certification", fmt.Sprintf("%s, %s%d calls of %d, %s%s spent of %s at most", c.State, least, c.Done, c.Calls, least, euros(c.Spent), euros(c.Most)))
	if c.Why != "" {
		p.KV("  Why", c.Why)
	}
	if !c.Current {
		p.KV("  Changed since", "it says nothing of the model as it is now")
	}
}

// findGatewayModel is the model of the catalog with this name.
func findGatewayModel(v gatewayadmin.GatewayCatalogView, name string) (gatewayadmin.GatewayModelView, bool) {
	i := slices.IndexFunc(v.Models, func(m gatewayadmin.GatewayModelView) bool { return m.Name == name })
	if i < 0 {
		return gatewayadmin.GatewayModelView{Name: name}, false
	}
	return v.Models[i], true
}

func showGatewayModel(p *cli.Printer, name string) func(gatewayadmin.GatewayCatalogView) {
	return func(v gatewayadmin.GatewayCatalogView) {
		if m, there := findGatewayModel(v, name); there {
			printGatewayModels(p, []gatewayadmin.GatewayModelView{m})
			printGatewayCertification(p, m)
		}
	}
}

func newRemoteGatewayCatalogCmd() *cobra.Command {
	return &cobra.Command{
		Use: "catalog", Short: "The providers, the public models, their prices and what each lacks to serve", Args: cobra.NoArgs,
		RunE: remoteRunE(func(cmd *cobra.Command, _ []string, c *cli.RemoteClient, p *cli.Printer) error {
			return showGateway(cmd, c, p, gatewayCatalogPath, func(v gatewayadmin.GatewayCatalogView) {
				p.Header("LLM gateway: providers and models")
				printGatewayRate(p, v.Rate)
				printGatewayProviders(p, v.Providers)
				printGatewayModels(p, v.Models)
			})
		}),
	}
}

func newRemoteGatewayRateCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "rate USD",
		Short: "Say how many dollars one euro buys, for the prices iterion is told of",
		Long: `Say how many dollars one euro buys, such as 1.17. The gateway counts in euros,
and iterion's own caps in dollars: the prices of the models that are on are told
again at this rate. It changes no budget of the gateway.`,
		Args: cobra.ExactArgs(1),
		RunE: remoteRunE(func(cmd *cobra.Command, args []string, c *cli.RemoteClient, p *cli.Printer) error {
			usd, err := parseEuros(args[0]) // six decimals at most, as an amount
			if err != nil {
				return fmt.Errorf("%q is not a rate, such as 1.17", args[0])
			}
			now, err := gatewayCatalog(cmd, c)
			if err != nil {
				return err
			}
			return decideGatewayCatalog(cmd, c, p, "PUT", "/api/gateway/rate", gatewayadmin.GatewayRateRequest{Rev: now.Rate.Rev, USD: usd},
				func(v gatewayadmin.GatewayCatalogView) { printGatewayRate(p, v.Rate) })
		}),
	}
}

func newRemoteGatewayProviderCmd() *cobra.Command {
	var name, address, keyEnv, keyFile string
	var orgs []string
	var allOrgs, on, off, unbilled bool
	cmd := &cobra.Command{
		Use:   "provider ID [--url URL] [--key-from-file PATH | --key-from-env NAME] [--orgs ID,… | --all-orgs] [--on | --off]",
		Short: "Connect a provider, or change it; what you do not name is kept",
		Long: `Connect an account at a company that serves models, or change it. What you do not
name is kept. Its key is read from a file ("-" for the standard input) or from the
environment, never from the command line, and no command shows it again: it is
sealed for its address, so another address takes the key again.

--off stops every call to it at once. --failures-unbilled is your word that a call
it fails costs nothing: without it, such a call counts what was held for it.`,
		Args: cobra.ExactArgs(1),
		RunE: remoteRunE(func(cmd *cobra.Command, args []string, c *cli.RemoteClient, p *cli.Printer) error {
			set := cmd.Flags().Changed
			now, err := gatewayCatalog(cmd, c)
			if err != nil {
				return err
			}
			var was gatewayadmin.GatewayProviderView
			if i := slices.IndexFunc(now.Providers, func(one gatewayadmin.GatewayProviderView) bool { return one.ID == args[0] }); i >= 0 {
				was = now.Providers[i]
			}
			req := gatewayadmin.GatewayProviderRequest{ID: args[0], Rev: was.Rev, Name: was.Name, BaseURL: was.BaseURL, Enabled: was.Enabled && !off || on,
				AllOrgs: was.AllOrgs, Orgs: was.Orgs, FailuresUnbilled: was.FailuresUnbilled}
			if set("name") {
				req.Name = name
			}
			if set("url") {
				req.BaseURL = address
			}
			if set("orgs") || set("all-orgs") {
				req.Orgs, req.AllOrgs = orgs, allOrgs
			}
			if set("failures-unbilled") {
				req.FailuresUnbilled = unbilled
			}
			if keyEnv != "" || keyFile != "" {
				if req.Key, err = cli.ReadSecretValue(keyEnv, keyFile, true); err != nil {
					return err
				}
			}
			return decideGatewayCatalog(cmd, c, p, "PUT", "/api/gateway/providers", req, func(v gatewayadmin.GatewayCatalogView) {
				printGatewayProviders(p, slices.DeleteFunc(v.Providers, func(one gatewayadmin.GatewayProviderView) bool { return one.ID != args[0] }))
			})
		}),
	}
	f := cmd.Flags()
	f.StringVar(&name, "name", "", "What people call it")
	f.StringVar(&address, "url", "", "Its address, before /v1/chat/completions")
	f.StringVar(&keyFile, "key-from-file", "", "Read its key from this file, - for the standard input")
	f.StringVar(&keyEnv, "key-from-env", "", "Read its key from this environment variable")
	f.StringSliceVar(&orgs, "orgs", nil, "The only organizations it serves, by ID")
	f.BoolVar(&allOrgs, "all-orgs", false, "It serves every organization")
	f.BoolVar(&on, "on", false, "Let calls go to it")
	f.BoolVar(&off, "off", false, "Send no call to it")
	f.BoolVar(&unbilled, "failures-unbilled", false, "A call it fails costs nothing")
	cmd.MarkFlagsMutuallyExclusive("on", "off")
	cmd.MarkFlagsMutuallyExclusive("orgs", "all-orgs")
	cmd.MarkFlagsMutuallyExclusive("key-from-file", "key-from-env")
	return cmd
}

func newRemoteGatewayModelCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "model", Short: "The public models of the gateway: what serves each, its prices, its certification"}
	cmd.AddCommand(newRemoteGatewayModelSetCmd(), newRemoteGatewayModelSwitchCmd(true), newRemoteGatewayModelSwitchCmd(false), newRemoteGatewayModelCertifyCmd(), &cobra.Command{
		Use: "unsuspend NAME", Short: "Put back in service a model that used more than was held for a call", Args: cobra.ExactArgs(1),
		RunE: remoteRunE(func(cmd *cobra.Command, args []string, c *cli.RemoteClient, p *cli.Printer) error {
			m, err := remoteGatewayModel(cmd, c, args[0])
			if err != nil {
				return err
			}
			return decideGatewayCatalog(cmd, c, p, "POST", "/api/gateway/models/unsuspend", gatewayadmin.GatewayUnsuspendRequest{Name: m.Name, Rev: m.Rev, SuspendedBy: m.SuspendedBy, SuspendedTimes: m.SuspendedTimes}, showGatewayModel(p, m.Name))
		}),
	})
	return cmd
}

// remoteGatewayModel reads one model, which must be there.
func remoteGatewayModel(cmd *cobra.Command, c *cli.RemoteClient, name string) (gatewayadmin.GatewayModelView, error) {
	v, err := gatewayCatalog(cmd, c)
	if err != nil {
		return gatewayadmin.GatewayModelView{}, err
	}
	m, there := findGatewayModel(v, name)
	if !there {
		return m, fmt.Errorf("the gateway has no model %q", name)
	}
	return m, nil
}

func newRemoteGatewayModelSetCmd() *cobra.Command {
	var provider, upstream, field, input, cached, output string
	var window, most, base, perItem int
	var efforts []string
	var images, force bool
	cmd := &cobra.Command{
		Use:   "set NAME [--provider ID] [--upstream ID] [--window N] [--max-output N] [--input EUR] [--cached EUR] [--output EUR]",
		Short: "Declare a public model, or change it; what you do not name is kept",
		Long: `Declare a public model, which is off at first, or change it. What you do not name is
kept. Prices are euros before tax per million tokens, 0 for free.

A model that is on keeps all that its certification covers: only its prices change.
Turn it off for the rest, and certify it again. A name that served does not shrink:
give the smaller model another name, or --force it.`,
		Args: cobra.ExactArgs(1),
		RunE: remoteRunE(func(cmd *cobra.Command, args []string, c *cli.RemoteClient, p *cli.Printer) error {
			set := cmd.Flags().Changed
			v, err := gatewayCatalog(cmd, c)
			if err != nil {
				return err
			}
			was, there := findGatewayModel(v, args[0])
			if !there {
				was.OutputField = catalog.MaxTokens
			}
			req := gatewayadmin.GatewayModelRequest{
				Name: was.Name, Rev: was.Rev, Provider: was.Provider, Upstream: was.Upstream, Window: was.Window, MaxOutput: was.MaxOutput, OutputField: was.OutputField,
				Efforts: was.Efforts, Images: was.Images, AllowanceBase: was.AllowanceBase, AllowancePerItem: was.AllowancePerItem,
				InputPrice: was.InputPrice, CachedPrice: was.CachedPrice, OutputPrice: was.OutputPrice, Force: force,
			}
			for flag, change := range map[string]func(){
				"provider": func() { req.Provider = provider }, "upstream": func() { req.Upstream = upstream }, "output-field": func() { req.OutputField = catalog.OutputField(field) },
				"window": func() { req.Window = window }, "max-output": func() { req.MaxOutput = most },
				"efforts": func() { req.Efforts = efforts }, "images": func() { req.Images = images },
				"allowance": func() { req.AllowanceBase = base }, "allowance-per-item": func() { req.AllowancePerItem = perItem },
			} {
				if set(flag) {
					change()
				}
			}
			for _, one := range []struct {
				flag, typed string
				into        **ledger.Micros
			}{{"input", input, &req.InputPrice}, {"cached", cached, &req.CachedPrice}, {"output", output, &req.OutputPrice}} {
				if !set(one.flag) {
					continue
				}
				m, err := parseEuros(one.typed)
				if err != nil {
					return fmt.Errorf("--%s: %w", one.flag, err)
				}
				*one.into = &m
			}
			return decideGatewayCatalog(cmd, c, p, "PUT", "/api/gateway/models", req, showGatewayModel(p, args[0]))
		}),
	}
	f := cmd.Flags()
	f.StringVar(&provider, "provider", "", "The provider that serves it, by ID")
	f.StringVar(&upstream, "upstream", "", "Its ID at the provider")
	f.IntVar(&window, "window", 0, "The tokens its input and its output may add up to")
	f.IntVar(&most, "max-output", 0, "The most tokens it writes, its reasoning included")
	f.StringVar(&field, "output-field", string(catalog.MaxTokens), "Where the provider reads the output cap: max_tokens or max_completion_tokens")
	f.StringSliceVar(&efforts, "efforts", nil, "The reasoning efforts it accepts")
	f.BoolVar(&images, "images", false, "It reads images, and bills them as tokens of its window alone")
	f.IntVar(&base, "allowance", 0, "The tokens its template adds to a request")
	f.IntVar(&perItem, "allowance-per-item", 0, "The tokens its template adds for each message and each tool")
	f.StringVar(&input, "input", "", "The price of its input")
	f.StringVar(&cached, "cached", "", "The price of its cached input")
	f.StringVar(&output, "output", "", "The price of its output")
	f.BoolVar(&force, "force", false, "Let a name that served offer less than it did")
	return cmd
}

func newRemoteGatewayModelSwitchCmd(on bool) *cobra.Command {
	short := "Serve a model no more; the runs under way fail at their next call"
	if on {
		short = "Serve a model, once it has its prices and its certification"
	}
	return &cobra.Command{
		Use: onOff(on) + " NAME", Short: short, Args: cobra.ExactArgs(1),
		RunE: remoteRunE(func(cmd *cobra.Command, args []string, c *cli.RemoteClient, p *cli.Printer) error {
			m, err := remoteGatewayModel(cmd, c, args[0])
			if err != nil {
				return err
			}
			return decideGatewayCatalog(cmd, c, p, "PUT", "/api/gateway/models/enabled", gatewayadmin.GatewayModelSwitchRequest{Name: m.Name, Rev: m.Rev, Enabled: on}, showGatewayModel(p, m.Name))
		}),
	}
}

// gatewayCertifyPoll is how often --wait looks.
var gatewayCertifyPoll = 5 * time.Second

func newRemoteGatewayModelCertifyCmd() *cobra.Command {
	var allowed string
	var wait bool
	cmd := &cobra.Command{
		Use:   "certify NAME [--max-cost EUR] [--wait]",
		Short: "Prove that a model keeps its bounds, with some 500 calls to its provider",
		Long: `Prove that a model keeps the bounds its budgets rest on, with some 500 calls to its
provider, billed to its account and counted in no budget of the gateway. Without
--max-cost, it says what they may cost and sends nothing.

It takes several minutes and goes on without you: "catalog" says how far it is, and
--wait stays until its end. If it measures more than a bound, the model serves
nothing until another certification passes, even if it is on.`,
		Args: cobra.ExactArgs(1),
		RunE: remoteRunE(func(cmd *cobra.Command, args []string, c *cli.RemoteClient, p *cli.Printer) error {
			m, err := remoteGatewayModel(cmd, c, args[0])
			if err != nil {
				return err
			}
			if allowed == "" {
				if m.CertificationCost == nil {
					return fmt.Errorf("it cannot be certified as it is: %s", m.Uncertifiable)
				}
				return fmt.Errorf("it may cost up to %s: run it again with --max-cost %s", euros(*m.CertificationCost), strings.TrimSuffix(euros(*m.CertificationCost), " €"))
			}
			most, err := parseEuros(allowed)
			if err != nil {
				return fmt.Errorf("--max-cost: %w", err)
			}
			path, body := "/api/gateway/models/certify", gatewayadmin.GatewayCertifyRequest{Name: m.Name, Rev: m.Rev, Most: most}
			if !wait {
				return decideGatewayCatalog(cmd, c, p, "POST", path, body, showGatewayModel(p, m.Name))
			}
			if _, err := c.Call(cmd.Context(), "POST", path, body, nil); err != nil {
				return err
			}
			for {
				select {
				case <-cmd.Context().Done():
					return cmd.Context().Err()
				case <-time.After(gatewayCertifyPoll):
				}
				if m, err = remoteGatewayModel(cmd, c, m.Name); err != nil {
					return err
				}
				if m.Certification != nil && m.Certification.State != catalog.CertificationRuns {
					break
				}
			}
			if p.Format == cli.OutputJSON {
				p.JSON(m)
			} else {
				printGatewayCertification(p, m)
			}
			if m.Certification.State != catalog.CertificationPassed {
				return fmt.Errorf("the certification of %s ended as %s", m.Name, m.Certification.State)
			}
			return nil
		}),
	}
	cmd.Flags().StringVar(&allowed, "max-cost", "", "What it may cost, in euros before tax")
	cmd.Flags().BoolVar(&wait, "wait", false, "Stay until its end")
	return cmd
}
