package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/iterion-cloud/iterion/pkg/cli"
	iterconfig "github.com/iterion-cloud/iterion/pkg/config"
	"github.com/iterion-cloud/iterion/pkg/migrate"
	"github.com/iterion-cloud/iterion/pkg/migrate/epoch"
	natsq "github.com/iterion-cloud/iterion/pkg/queue/nats"
	"github.com/iterion-cloud/iterion/pkg/secrets"
	"github.com/iterion-cloud/iterion/pkg/secrets/keyagreement"
	"github.com/iterion-cloud/iterion/pkg/store"
	mongostore "github.com/iterion-cloud/iterion/pkg/store/mongo"
)

var migrateEpochOpts struct {
	census     bool
	apply      bool
	resume     bool
	verify     bool
	abort      bool
	steps      []string
	storeDir   string
	configPath string
}

// `iterion migrate epoch` runs the registered data-migration steps
// (pkg/migrate/epoch) against one store and its ledger.
var migrateEpochCmd = &cobra.Command{
	Use:   "epoch (--census | --apply | --resume | --verify | --abort --step <id>)",
	Short: "Run the registered data-migration steps against a store and its ledger",
	Long: `Run the data-migration steps this binary registers, in order, against one
store, recording every action in its ledger: the schema_migrations
collection in cloud mode (ITERION_MODE=cloud, ITERION_MONGO_URI), the
schema_migrations.json file under the store root otherwise (--store-dir,
default: the store the working directory resolves to).

  --census  count and fingerprint what each step would change, reading the
            store through a read-only handle; record the census. Then run
            every census item (the v8 cut's preflight, pkg/migrate/preflight)
            on the same handle: what the store still holds that the cut must
            drain, answer or carry. The items record nothing, and a store
            that did not change gives the same report and fingerprint.
  --apply   apply each step whose census still matches the store (same
            fingerprint, same count), then verify it at zero. A step already
            applied with nothing left is a no-op, recorded as such. A step
            whose last apply was interrupted is refused.
  --resume  --apply, continuing a step whose apply was interrupted.
  --verify  count what each step still has to change; exit non-zero unless
            every step is applied and at zero.
  --abort   remove the ledger entry of the one step --step names, censused
            or applying, by a compare-and-delete that records who aborted,
            when and the entry removed (beside the ledger, never in it): the
            step is absent again, as before its census. Only a step whose
            apply writes nothing beyond the ledger takes it; an applied step,
            or one whose apply wrote records, is rolled back by restoring
            the dump taken before the window.

--json prints {mode, backend, location, steps, preflight, unknown, error};
preflight is {fingerprint, items: [{id, version, summary, applies, reason,
count, fingerprint, breakdown, refs, notes, error}]}. A step needing a
capability this binary does not compile in refuses to apply. On a Mongo
store, --census, --apply and --resume read the queue (ITERION_NATS_URL)
read-only for the steps that need it: the fleet registry for a step held to
the fleet, the run and dead-letter streams for one whose census reads them
(exact-births); they list the object-storage bucket (ITERION_S3_*) read-only
for a step whose census lists it (exact-births). The boot floor of 'iterion
server' and 'iterion runner' reads the same ledger (see
--` + migrate.FloorHatchFlag + ` on either).`,
	Args: cobra.NoArgs,
	RunE: runMigrateEpoch,
}

func init() {
	f := migrateEpochCmd.Flags()
	f.BoolVar(&migrateEpochOpts.census, "census", false, "Count and fingerprint what each step would change, read-only, and record it")
	f.BoolVar(&migrateEpochOpts.apply, "apply", false, "Apply each step whose census still matches the store")
	f.BoolVar(&migrateEpochOpts.resume, "resume", false, "Apply, continuing a step whose apply was interrupted")
	f.BoolVar(&migrateEpochOpts.verify, "verify", false, "Count what each step still has to change; fail unless all are applied and at zero")
	f.BoolVar(&migrateEpochOpts.abort, "abort", false, "Remove the censused or applying ledger entry of the one step --step names, recording the abort; only a step whose apply writes nothing beyond the ledger")
	f.StringSliceVar(&migrateEpochOpts.steps, "step", nil, "Only these step ids (repeatable; default excludes explicit-only steps; --abort takes exactly one)")
	f.StringVar(&migrateEpochOpts.storeDir, "store-dir", "", "Filesystem store to migrate (local mode; default: the resolved store of the working directory)")
	f.StringVar(&migrateEpochOpts.configPath, "config", "", "Path to YAML config (env vars take precedence)")
}

type migrateEpochResult struct {
	Mode     string           `json:"mode"`
	Backend  migrate.Backend  `json:"backend"`
	Location string           `json:"location"`
	Steps    []migrate.Report `json:"steps"`
	// Preflight is the census items' report; --census only.
	Preflight *migrate.CensusReport `json:"preflight,omitempty"`
	Unknown   []migrateUnknown      `json:"unknown,omitempty"`
	Error     string                `json:"error,omitempty"`
}

// migrateUnknown is a ledger entry of a step this binary does not know.
type migrateUnknown struct {
	StepID string        `json:"step_id"`
	State  migrate.State `json:"state"`
	// ApplyRecorded is true when the ledger records an apply of the step,
	// finished or not.
	ApplyRecorded bool `json:"apply_recorded"`
	// recorded names the entry as the boot floor's refusal does
	// (migrate.Entry.Recorded).
	recorded string
}

func migrateEpochMode() (string, error) {
	var modes []string
	for name, on := range map[string]bool{
		"census": migrateEpochOpts.census, "apply": migrateEpochOpts.apply,
		"resume": migrateEpochOpts.resume, "verify": migrateEpochOpts.verify,
		"abort": migrateEpochOpts.abort,
	} {
		if on {
			modes = append(modes, name)
		}
	}
	if len(modes) != 1 {
		return "", fmt.Errorf("%w: migrate epoch: pass exactly one of --census, --apply, --resume, --verify, --abort", cli.ErrUserInput)
	}
	if modes[0] == "abort" && len(migrateEpochOpts.steps) != 1 {
		return "", fmt.Errorf("%w: migrate epoch --abort removes the entry of exactly one step: name it with one --step <id> (%d given)", cli.ErrUserInput, len(migrateEpochOpts.steps))
	}
	return modes[0], nil
}

// migrateEpochRegistry is the seam `migrate epoch` reads the compiled steps
// through (epoch.Registry). Only a test swaps it, restoring it in t.Cleanup,
// and such a test never runs in parallel.
var migrateEpochRegistry = epoch.Registry

// migrateEpochRunner is the runner `migrate epoch` drives: the compiled
// steps, the store's ledger and handles, and every capability this binary
// compiles in (compiledCapabilities), the epoch's then the tokens, so a step
// that needs a token applies only on a binary that mints it.
func migrateEpochRunner(reg *migrate.Registry, ledger migrate.Ledger, handles *migrate.Handles) *migrate.Runner {
	host, _ := os.Hostname()
	return &migrate.Runner{
		Registry:     reg,
		Ledger:       ledger,
		Handles:      handles,
		Capabilities: migrate.NewCapabilities(compiledCapabilities()...),
		Actor:        fmt.Sprintf("iterion %s on %s pid %d", cli.Version(), host, os.Getpid()),
	}
}

func runMigrateEpoch(cmd *cobra.Command, _ []string) error {
	mode, err := migrateEpochMode()
	if err != nil {
		return err
	}
	cfg, err := iterconfig.Load(iterconfig.LoadOptions{
		YAMLPath:         migrateEpochOpts.configPath,
		DefaultLogFormat: iterconfig.LogFormatHuman,
	})
	if err != nil {
		return fmt.Errorf("migrate epoch: load config: %w", err)
	}
	if err := applyMajorityTimeouts(cfg); err != nil {
		return fmt.Errorf("migrate epoch: %w", err)
	}
	reg, err := migrateEpochRegistry()
	if err != nil {
		return err
	}
	steps, err := reg.Select(migrateEpochOpts.steps)
	if err != nil {
		return fmt.Errorf("%w: %w", cli.ErrUserInput, err)
	}
	ctx := cmd.Context()
	ledger, handles, closeTarget, err := openMigrateEpochTarget(ctx, cfg)
	if err != nil {
		return err
	}
	defer closeTarget()

	closeQueue, err := bindMigrateEpochQueue(ctx, mode, handles, steps, natsMigrateEpochQueue(natsConfig(cfg, nil)))
	if err != nil {
		return err
	}
	defer closeQueue()
	closeBucket, err := bindMigrateEpochBucket(ctx, mode, handles, steps, s3MigrateEpochBucket(cfg.S3))
	if err != nil {
		return err
	}
	defer closeBucket()

	runner := migrateEpochRunner(reg, ledger, handles)
	var reports []migrate.Report
	var preflight *migrate.CensusReport
	switch mode {
	case "census":
		reports, err = runner.Census(ctx, migrateEpochOpts.steps)
		items, ierr := runner.CensusItems(ctx)
		preflight, err = &items, errors.Join(err, ierr)
	case "apply":
		reports, err = runner.Apply(ctx, migrateEpochOpts.steps, migrate.ApplyOptions{})
	case "resume":
		reports, err = runner.Apply(ctx, migrateEpochOpts.steps, migrate.ApplyOptions{Resume: true})
	case "verify":
		reports, err = runner.Verify(ctx, migrateEpochOpts.steps)
	case "abort":
		var rep migrate.Report
		rep, err = runner.Abort(ctx, migrateEpochOpts.steps[0])
		reports = []migrate.Report{rep}
	}
	res := migrateEpochResult{Mode: mode, Backend: handles.Backend(), Location: handles.Location(), Steps: reports, Preflight: preflight}
	if res.Steps == nil {
		res.Steps = []migrate.Report{}
	}
	unknown, uerr := runner.Unknown(ctx)
	err = errors.Join(err, uerr)
	for _, e := range unknown {
		res.Unknown = append(res.Unknown, migrateUnknown{StepID: e.StepID, State: e.State, ApplyRecorded: e.Apply != nil, recorded: e.Recorded()})
	}
	if err != nil {
		res.Error = err.Error()
	}

	p := newPrinter()
	if jsonOutput {
		p.JSON(res)
		if err != nil {
			return fmt.Errorf("%v: %w", err, cli.ErrReported)
		}
		return nil
	}
	printMigrateEpoch(p, res, len(reg.Steps()))
	return err
}

// migrateEpochQueue opens what `migrate epoch` reads of the queue: the fleet
// registry and the run and dead-letter streams, each read-only, each
// returned with what closes it.
type migrateEpochQueue struct {
	fleet func(context.Context) (migrate.FleetWatcher, func(), error)
	drain func(context.Context) (migrate.QueueReader, func(), error)
}

// natsMigrateEpochQueue opens the readers on the broker cfg names: the fleet
// registry reader (natsq.OpenFleetReader) and the drain reader
// (natsq.OpenDrainReader). Neither provisions a stream, a bucket or a
// consumer, writes an epoch or joins presence.
func natsMigrateEpochQueue(cfg natsq.Config) migrateEpochQueue {
	return migrateEpochQueue{
		fleet: func(ctx context.Context) (migrate.FleetWatcher, func(), error) {
			r, err := natsq.OpenFleetReader(ctx, cfg)
			if err != nil {
				return nil, nil, err
			}
			return r, r.Close, nil
		},
		drain: func(ctx context.Context) (migrate.QueueReader, func(), error) {
			r, err := natsq.OpenDrainReader(ctx, cfg)
			if err != nil {
				return nil, nil, err
			}
			return drainQueueReader{r: r}, r.Close, nil
		},
	}
}

// bindMigrateEpochQueue binds on a Mongo store what the selected steps read
// of the queue, at --census, --apply and --resume: the fleet registry for a
// step with a fleet rule (FleetGuard, FleetEmpty), the run and dead-letter
// streams for a step that declares QueueDrain. --verify and --abort read
// neither, and a filesystem store has no queue. It returns what closes the
// readers it opened, which it closes itself when it fails.
func bindMigrateEpochQueue(ctx context.Context, mode string, handles *migrate.Handles, steps []migrate.Step, open migrateEpochQueue) (func(), error) {
	var closers []func()
	closeAll := func() {
		for i := len(closers) - 1; i >= 0; i-- {
			closers[i]()
		}
	}
	if handles.Backend() != migrate.BackendMongo || mode == "verify" || mode == "abort" {
		return closeAll, nil
	}
	fleet := slices.ContainsFunc(steps, func(s migrate.Step) bool {
		req := s.Requirements()
		return req.FleetGuard || req.FleetEmpty
	})
	drain := slices.ContainsFunc(steps, func(s migrate.Step) bool { return s.Requirements().QueueDrain })
	if fleet {
		reader, closeReader, err := open.fleet(ctx)
		if err != nil {
			return nil, fmt.Errorf("migrate epoch: open fleet registry: %w", err)
		}
		closers = append(closers, closeReader)
		handles.WithFleet(reader)
	}
	if drain {
		reader, closeReader, err := open.drain(ctx)
		if err != nil {
			closeAll()
			return nil, fmt.Errorf("migrate epoch: open the queue's run and dead-letter streams: %w", err)
		}
		closers = append(closers, closeReader)
		handles.WithQueue(reader)
	}
	return closeAll, nil
}

// migrateEpochBucket is what `migrate epoch` lists of the object-storage
// bucket: open builds the read-only lister over the bucket the configuration
// names and returns it with what closes it; when the configuration names no
// bucket, open is nil and none says why.
type migrateEpochBucket struct {
	open func(context.Context) (migrate.BucketReader, func(), error)
	none string
}

// s3MigrateEpochBucket lists the bucket cfg names through the cloud blob
// client (newCloudBlob), whose listing reads keys alone (blob.PrefixLister).
func s3MigrateEpochBucket(cfg iterconfig.S3Config) migrateEpochBucket {
	if cfg.Bucket == "" {
		return migrateEpochBucket{none: "ITERION_S3_BUCKET is not set"}
	}
	return migrateEpochBucket{open: func(ctx context.Context) (migrate.BucketReader, func(), error) {
		c, err := newCloudBlob(ctx, cfg)
		if err != nil {
			return nil, nil, err
		}
		return c, func() { _ = c.Close() }, nil
	}}
}

// bindMigrateEpochBucket binds on a Mongo store, at --census, --apply and
// --resume, the object-storage bucket a selected step lists (BucketScan): its
// read-only lister, or, when the configuration names no bucket, why there is
// none (Handles.WithoutBucket). --verify and --abort list nothing, and a
// filesystem store has no bucket. It returns what closes the lister it
// opened.
func bindMigrateEpochBucket(ctx context.Context, mode string, handles *migrate.Handles, steps []migrate.Step, bucket migrateEpochBucket) (func(), error) {
	nothing := func() {}
	if handles.Backend() != migrate.BackendMongo || mode == "verify" || mode == "abort" {
		return nothing, nil
	}
	if !slices.ContainsFunc(steps, func(s migrate.Step) bool { return s.Requirements().BucketScan }) {
		return nothing, nil
	}
	if bucket.open == nil {
		handles.WithoutBucket(bucket.none)
		return nothing, nil
	}
	reader, closeReader, err := bucket.open(ctx)
	if err != nil {
		return nil, fmt.Errorf("migrate epoch: open the object-storage bucket: %w", err)
	}
	handles.WithBucket(reader)
	return closeReader, nil
}

// drainStateReader is what drainQueueReader reads: natsq.DrainReader.
type drainStateReader interface {
	RunStreams(context.Context) (natsq.DrainState, error)
}

// drainQueueReader is the queue's drain reader as the migrate seam reads it
// (migrate.QueueReader).
type drainQueueReader struct{ r drainStateReader }

// QueueStreams implements migrate.QueueReader.
func (d drainQueueReader) QueueStreams(ctx context.Context) ([]migrate.QueueStream, []string, error) {
	st, err := d.r.RunStreams(ctx)
	if err != nil {
		return nil, nil, err
	}
	out := make([]migrate.QueueStream, len(st.Streams))
	for i, s := range st.Streams {
		out[i] = migrate.QueueStream{Name: s.Name, DeadLetter: s.DLQ, Messages: s.Msgs, LastSeq: s.LastSeq}
	}
	return out, slices.Clone(st.Absent), nil
}

// openMigrateEpochTarget opens the ledger and handles of the store the
// configuration names: the Mongo database in cloud mode, a filesystem
// store otherwise.
func openMigrateEpochTarget(ctx context.Context, cfg iterconfig.Config) (migrate.Ledger, *migrate.Handles, func(), error) {
	if cfg.Mode == iterconfig.ModeCloud {
		if migrateEpochOpts.storeDir != "" {
			return nil, nil, nil, fmt.Errorf("%w: migrate epoch: --store-dir names a filesystem store and ITERION_MODE=cloud migrates the Mongo database", cli.ErrUserInput)
		}
		if cfg.Mongo.URI == "" {
			return nil, nil, nil, errors.New("migrate epoch: ITERION_MODE=cloud needs ITERION_MONGO_URI")
		}
		mdb, err := mongostore.OpenMigrationDatabase(ctx, cfg.Mongo.URI, cfg.Mongo.DB)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("migrate epoch: %w", err)
		}
		closeDB := func() {
			closeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = mdb.Close(closeCtx)
		}
		h, err := migrate.ForMongo(mdb.DB())
		if err != nil {
			closeDB()
			return nil, nil, nil, err
		}
		keyagreement.SetFallbackWarn(warnOnStderr)
		sealer, err := migrateEpochSealer(cfg, os.Stderr)
		if err != nil {
			closeDB()
			return nil, nil, nil, err
		}
		h.WithSealer(sealer).WithLedgerWriteTimeout(mongostore.LedgerWriteTimeout)
		return mongostore.NewSchemaMigrations(mdb.DB()), h, closeDB, nil
	}
	cwd, err := os.Getwd()
	if err != nil {
		return nil, nil, nil, fmt.Errorf("migrate epoch: working directory: %w", err)
	}
	root := store.ResolveStoreDir(cwd, migrateEpochOpts.storeDir)
	h, err := migrate.OpenFS(root)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("migrate epoch: %w", err)
	}
	return migrate.NewFSLedger(root), h, func() { _ = h.Close() }, nil
}

// migrateEpochSealer builds the secrets key ring the cloud server seals
// with, from the same configuration (ITERION_SECRETS_KEY, or
// ITERION_SECRETS_KEYS with ITERION_SECRETS_KEY_ID), for the steps that
// seal what they write (password-hash-sealing) and for the password hash
// re-seal. A cloud configuration without key material is refused when it
// loads; key material that does not build a ring is an error here.
func migrateEpochSealer(cfg iterconfig.Config, warn io.Writer) (secrets.KeyedSealer, error) {
	if cfg.Auth.SecretsKey == "" && cfg.Auth.SecretsKeys == "" {
		return nil, errors.New("migrate: no secrets key ring (ITERION_SECRETS_KEY, or ITERION_SECRETS_KEYS with ITERION_SECRETS_KEY_ID)")
	}
	// Given both, the tools do what the server does: the ring wins and the
	// bare key is ignored, said on stderr. The report names the ring it used.
	if strings.TrimSpace(cfg.Auth.SecretsKey) != "" && strings.TrimSpace(cfg.Auth.SecretsKeys) != "" {
		fmt.Fprintln(warn, "warning: ITERION_SECRETS_KEY is set but ITERION_SECRETS_KEYS wins; the bare key is ignored")
	}
	sealer, err := secrets.NewKeyRingFromConfig(cfg.Auth.SecretsKey, cfg.Auth.SecretsKeys, cfg.Auth.SecretsKeyID)
	if err != nil {
		return nil, fmt.Errorf("migrate: build the secrets key ring: %w", err)
	}
	return sealer, nil
}

func printMigrateEpoch(p *cli.Printer, res migrateEpochResult, registered int) {
	p.Header(fmt.Sprintf("migrate epoch --%s", res.Mode))
	p.KV("store", fmt.Sprintf("%s %s", res.Backend, res.Location))
	if registered == 0 {
		p.Line("No migration step is registered in this binary: the runner ships dormant.")
	} else {
		count := map[string]string{"census": "TO CHANGE", "apply": "CHANGED", "resume": "CHANGED", "verify": "REMAINING", "abort": "COUNT"}[res.Mode]
		rows := make([][]string, 0, len(res.Steps))
		for _, r := range res.Steps {
			detail := r.Fingerprint
			if r.Error != "" {
				detail = r.Error
			}
			if len(r.Notes) > 0 {
				detail = strings.TrimSpace(fmt.Sprintf("%s (%d note(s) below)", detail, len(r.Notes)))
			}
			rows = append(rows, []string{r.StepID, string(r.Outcome), string(r.State), fmt.Sprint(r.Count), detail})
		}
		p.Table([]string{"STEP", "OUTCOME", "STATE", count, "DETAIL"}, rows)
		printMigrateEpochNotes(p, res.Steps)
	}
	if res.Preflight != nil {
		printMigrateEpochPreflight(p, *res.Preflight)
	}
	for _, u := range res.Unknown {
		p.Line("! the ledger records step %s (%s), which this binary does not know", u.StepID, u.recorded)
	}
}

// printMigrateEpochNotes prints each step's notes after the table, one
// line per note and whole: a table cell is cut for the terminal, and a
// census's notes are its report.
func printMigrateEpochNotes(p *cli.Printer, steps []migrate.Report) {
	for _, r := range steps {
		if len(r.Notes) == 0 {
			continue
		}
		p.Blank()
		p.Header(r.StepID + " notes")
		for _, n := range r.Notes {
			p.Line("  %s", n)
		}
	}
}

// printMigrateEpochPreflight prints the census items: one row each, its
// count and breakdown, its reason when it does not apply, its error when
// it failed; the names it lists are in --json.
func printMigrateEpochPreflight(p *cli.Printer, rep migrate.CensusReport) {
	p.Blank()
	p.Header("census preflight")
	rows := make([][]string, 0, len(rep.Items))
	for _, it := range rep.Items {
		count, detail := fmt.Sprint(it.Count), migrateEpochBreakdown(it.Breakdown)
		switch {
		case it.Error != "":
			count, detail = "-", it.Error
		case !it.Applies:
			count, detail = "n/a", it.Reason
		case len(it.Refs) > 0:
			detail = strings.TrimSpace(fmt.Sprintf("%s (%d named in --json)", detail, len(it.Refs)))
		}
		rows = append(rows, []string{it.ID, fmt.Sprintf("v%d", it.Version), count, detail})
		for _, n := range it.Notes {
			rows = append(rows, []string{"", "", "", "note: " + n})
		}
	}
	p.Table([]string{"ITEM", "VERSION", "COUNT", "DETAIL"}, rows)
	if rep.Fingerprint != "" {
		p.KV("fingerprint", rep.Fingerprint)
	}
}

// migrateEpochBreakdown renders a breakdown as "key=value" pairs in key
// order, its zero entries left out.
func migrateEpochBreakdown(b map[string]int64) string {
	keys := make([]string, 0, len(b))
	for k, v := range b {
		if v != 0 {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	parts := make([]string, len(keys))
	for i, k := range keys {
		parts[i] = fmt.Sprintf("%s=%d", k, b[k])
	}
	return strings.Join(parts, " ")
}
