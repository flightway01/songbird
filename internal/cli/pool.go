package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/flightway01/songbird/internal/audit"
	"github.com/flightway01/songbird/internal/config"
	"github.com/flightway01/songbird/internal/gateway"
	"github.com/flightway01/songbird/internal/pool/agent"
	"github.com/flightway01/songbird/internal/pool/coord"
	"github.com/flightway01/songbird/internal/pool/pki"
	"github.com/flightway01/songbird/internal/pool/wire"
	"github.com/flightway01/songbird/internal/store"
)

const machinesUsage = `usage:
  songbird machines invite [--name NAME] [--approve] [--ttl 1h] [--config FILE]
  songbird machines list [--json] [--config FILE]
  songbird machines approve ID [--config FILE]
  songbird machines revoke ID [--config FILE]`

// isHelp reports whether a is a request for help.
func isHelp(a string) bool {
	switch a {
	case "-h", "-help", "--help", "help":
		return true
	}
	return false
}

// subHelp prints usage and the subcommand's flags to stdout when args ask
// for help, so `songbird machines invite --help` exits 0 like `--help` on
// the group does.
func subHelp(fs *flag.FlagSet, usage string, args []string, stdout io.Writer) bool {
	for _, a := range args {
		if a == "--" {
			break
		}
		if a == "-h" || a == "-help" || a == "--help" {
			fmt.Fprintln(stdout, usage)
			fmt.Fprintf(stdout, "\nflags for %s:\n", fs.Name())
			fs.SetOutput(stdout)
			fs.PrintDefaults()
			return true
		}
	}
	return false
}

// openPool loads the config and opens its store for a pool admin command.
func openPool(ctx context.Context, name, cfgPath string, stderr io.Writer) (*config.Config, *store.SQLite, bool) {
	cfg, ok := loadConfig(name, cfgPath, stderr)
	if !ok {
		return nil, nil, false
	}
	st, err := store.OpenSQLite(ctx, cfg.DataDir)
	if err != nil {
		fmt.Fprintf(stderr, "songbird %s: %v\n", name, err)
		return nil, nil, false
	}
	return cfg, st, true
}

// runMachines is `songbird machines invite|list|approve|revoke`.
func runMachines(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, machinesUsage)
		return ExitUsage
	}
	if isHelp(args[0]) {
		fmt.Fprintln(stdout, machinesUsage)
		return ExitOK
	}
	sub := args[0]
	fs := newFlagSet("machines "+sub, stderr)
	cfgPath := fs.String("config", "", "config file")
	var name *string
	var approve, asJSON *bool
	var ttl *time.Duration
	wantPos := 0
	switch sub {
	case "invite":
		name = fs.String("name", "", "name for the machine")
		approve = fs.Bool("approve", false, "approve the machine when it joins")
		ttl = fs.Duration("ttl", time.Hour, "how long the invite stays usable")
	case "list":
		asJSON = fs.Bool("json", false, "print as JSON")
	case "approve", "revoke":
		wantPos = 1
	default:
		fmt.Fprintf(stderr, "songbird machines: unknown subcommand %q\n%s\n", sub, machinesUsage)
		return ExitUsage
	}
	if subHelp(fs, machinesUsage, args[1:], stdout) {
		return ExitOK
	}
	pos, err := parseFlags(fs, args[1:])
	if err != nil {
		return flagExit(err)
	}
	if len(pos) != wantPos {
		fmt.Fprintln(stderr, machinesUsage)
		return ExitUsage
	}
	cfg, st, ok := openPool(ctx, "machines "+sub, *cfgPath, stderr)
	if !ok {
		return ExitError
	}
	defer st.Close()
	now := time.Now()
	var al *audit.Log
	if sub != "list" {
		if al, err = audit.Open(cfg.AuditPath()); err != nil {
			fmt.Fprintf(stderr, "songbird machines %s: refused, %v\n", sub, err)
			return ExitError
		}
	}
	switch sub {
	case "invite":
		if *ttl <= 0 {
			fmt.Fprintln(stderr, "songbird machines invite: --ttl must be positive")
			return ExitUsage
		}
		if *name != "" && wire.Clean(*name, wire.MaxText) != *name {
			fmt.Fprintln(stderr, "songbird machines invite: --name may hold only letters, digits, spaces and ._:/()+@,=-")
			return ExitUsage
		}
		ca, err := pki.LoadOrCreateCA(coord.CADir(cfg.DataDir))
		if err != nil {
			fmt.Fprintf(stderr, "songbird machines invite: %v\n", err)
			return ExitError
		}
		var token string
		detail := "pending_on_join"
		if *approve {
			detail = "approved_on_join"
		}
		_, err = al.Do(audit.OSUser(), audit.MachineInvited, audit.Target{Kind: "invite", Name: *name, Detail: detail}, func() (audit.Target, error) {
			var err error
			token, err = coord.CreateInvite(ctx, st, *name, *approve, *ttl, now)
			return audit.Target{}, err
		})
		if err != nil {
			// An invite whose token is never shown cannot be used.
			fmt.Fprintf(stderr, "songbird machines invite: %v\n", err)
			return ExitError
		}
		// Only the command goes to stdout, so it can be piped.
		fmt.Fprintln(stdout, coord.JoinCommand(cfg.Pool.AdvertiseAddr(), token, ca.Pin()))
		state := "pending until approved"
		if *approve {
			state = "approved on joining"
		}
		fmt.Fprintf(stderr, "invite valid until %s, single use; the machine will be %s\n", now.Add(*ttl).Format(time.RFC3339), state)
		return ExitOK
	case "list":
		return machinesList(ctx, st, cfg, *asJSON, stdout, stderr)
	default:
		status := store.MachineApproved
		if sub == "revoke" {
			status = store.MachineRevoked
		}
		id := pos[0]
		if !wire.ValidMachineID(id) {
			fmt.Fprintf(stderr, "songbird machines %s: %q is not a machine id\n", sub, id)
			return ExitUsage
		}
		action := audit.MachineApproved
		if sub == "revoke" {
			action = audit.MachineRevoked
		}
		_, err := al.Do(audit.OSUser(), action, audit.Target{Kind: "machine", ID: id}, func() (audit.Target, error) {
			return audit.Target{}, st.SetMachineStatus(ctx, id, status, now)
		})
		switch {
		case errors.Is(err, store.ErrNotFound):
			fmt.Fprintf(stderr, "songbird machines %s: no machine with id %s\n", sub, id)
			return ExitError
		case errors.Is(err, store.ErrUsed):
			fmt.Fprintf(stderr, "songbird machines %s: %s is revoked; a revoked machine must join again with a new invite\n", sub, id)
			return ExitError
		case err != nil:
			fmt.Fprintf(stderr, "songbird machines %s: %v\n", sub, err)
			return ExitError
		}
		if sub == "revoke" {
			fmt.Fprintf(stdout, "revoked %s; a running coordinator closes its connections within a second\n", id)
		} else {
			fmt.Fprintf(stdout, "approved %s\n", id)
		}
		return ExitOK
	}
}

type machineEntry struct {
	ID          string    `json:"id"`
	Name        string    `json:"name"`
	Hostname    string    `json:"hostname"`
	Class       string    `json:"class"`
	Status      string    `json:"status"`
	Online      bool      `json:"online"`
	LastSeen    time.Time `json:"last_seen,omitzero"`
	CertExpires time.Time `json:"cert_expires,omitzero"`
}

func machinesList(ctx context.Context, st *store.SQLite, cfg *config.Config, asJSON bool, stdout, stderr io.Writer) int {
	ms, err := st.ListMachines(ctx)
	if err != nil {
		fmt.Fprintf(stderr, "songbird machines list: %v\n", err)
		return ExitError
	}
	// last_seen is written at most every 15 s, so "online" allows for that.
	window := max(cfg.Pool.MachineTimeout.D(), 15*time.Second) + cfg.Pool.HeartbeatInterval.D()
	var list []machineEntry
	for _, m := range ms {
		list = append(list, machineEntry{ID: m.ID, Name: m.Name, Hostname: m.Hostname, Class: m.Class, Status: m.Status,
			Online:   m.Status != store.MachineRevoked && !m.LastSeen.IsZero() && time.Since(m.LastSeen) < window,
			LastSeen: m.LastSeen, CertExpires: m.CertExpires})
	}
	if asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		enc.Encode(list)
		return ExitOK
	}
	ts := func(t time.Time) string {
		if t.IsZero() {
			return "-"
		}
		return t.Format(time.RFC3339)
	}
	tw := tabwriter.NewWriter(stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tNAME\tCLASS\tSTATUS\tONLINE\tLAST SEEN\tCERT EXPIRES")
	for _, e := range list {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%v\t%s\t%s\n", e.ID, e.Name, e.Class, e.Status, e.Online, ts(e.LastSeen), ts(e.CertExpires))
	}
	tw.Flush()
	return ExitOK
}

const modelsUsage = `usage:
  songbird models add FILE --name NAME [--config FILE]
  songbird models list [--config FILE]`

// runModels is `songbird models add|list`.
func runModels(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) > 0 && isHelp(args[0]) {
		fmt.Fprintln(stdout, modelsUsage)
		return ExitOK
	}
	if len(args) == 0 || (args[0] != "add" && args[0] != "list") {
		fmt.Fprintln(stderr, modelsUsage)
		return ExitUsage
	}
	sub := args[0]
	fs := newFlagSet("models "+sub, stderr)
	cfgPath := fs.String("config", "", "config file")
	name := fs.String("name", "", "model name used in routing (add)")
	if subHelp(fs, modelsUsage, args[1:], stdout) {
		return ExitOK
	}
	pos, err := parseFlags(fs, args[1:])
	if err != nil {
		return flagExit(err)
	}
	if (sub == "add" && (len(pos) != 1 || *name == "")) || (sub == "list" && len(pos) != 0) {
		fmt.Fprintln(stderr, modelsUsage)
		return ExitUsage
	}
	cfg, st, ok := openPool(ctx, "models "+sub, *cfgPath, stderr)
	if !ok {
		return ExitError
	}
	defer st.Close()
	if sub == "add" {
		al, err := audit.Open(cfg.AuditPath())
		if err != nil {
			fmt.Fprintf(stderr, "songbird models add: refused, %v\n", err)
			return ExitError
		}
		var m store.Model
		_, err = al.Do(audit.OSUser(), audit.ModelAdded, audit.Target{}, func() (audit.Target, error) {
			var err error
			m, err = coord.AddModel(ctx, st, cfg.DataDir, pos[0], *name, time.Now())
			return audit.Target{Kind: "model", Name: m.Name, SHA256: m.SHA256}, err
		})
		if err != nil {
			fmt.Fprintf(stderr, "songbird models add: %v\n", err)
			return ExitError
		}
		fmt.Fprintf(stdout, "added %s: %d bytes, sha256 %s\n", m.Name, m.Size, m.SHA256)
		return ExitOK
	}
	ms, err := st.ListModels(ctx)
	if err != nil {
		fmt.Fprintf(stderr, "songbird models list: %v\n", err)
		return ExitError
	}
	tw := tabwriter.NewWriter(stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "NAME\tSIZE\tSHA256\tMIN\tMAX")
	for _, m := range ms {
		p := cfg.Pool.Policy(m.Name)
		fmt.Fprintf(tw, "%s\t%d\t%s\t%d\t%d\n", m.Name, m.Size, m.SHA256, p.MinReplicas, p.MaxReplicas)
	}
	tw.Flush()
	return ExitOK
}

const agentUsage = `usage:
  songbird agent join --coordinator HOST:PORT --token TOKEN --pin sha256:HEX [--data-dir DIR] [--name NAME] [--class server|laptop]
  songbird agent run [--data-dir DIR] [--engine PATH] [--engine-arg ARG]... [--seed-dir DIR]...
                     [--cache-budget BYTES] [--memory-budget BYTES] [--slots N] [--idle-after 5m] [--drain-limit 60s]
                     [--engine-ports LO-HI] [--unreachable-grace 2m] [--log-level info]

  agent run exits non-zero when the coordinator refuses this machine's certificate
  (revoked, or expired); it stops its engines first. Re-enrol with a new invite.`

// guardMode is the hidden `songbird agent` mode for the engine guard.
const guardMode = "__engine-guard"

type listFlag []string

func (l *listFlag) String() string     { return strings.Join(*l, ",") }
func (l *listFlag) Set(v string) error { *l = append(*l, v); return nil }

// runAgent is `songbird agent join|run`.
func runAgent(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) > 0 && isHelp(args[0]) {
		fmt.Fprintln(stdout, agentUsage)
		return ExitOK
	}
	if len(args) == 2 && args[0] == guardMode {
		// Hidden: the engine guard the agent starts beside each engine.
		pgid, err := strconv.Atoi(args[1])
		if err != nil {
			return ExitUsage
		}
		return agent.RunGuard(os.Stdin, pgid, 10*time.Second, stderr)
	}
	if len(args) == 0 || (args[0] != "join" && args[0] != "run") {
		fmt.Fprintln(stderr, agentUsage)
		return ExitUsage
	}
	sub := args[0]
	fs := newFlagSet("agent "+sub, stderr)
	dataDir := fs.String("data-dir", "./songbird-agent", "the agent's own data directory")
	if sub == "join" {
		return agentJoin(ctx, fs, dataDir, args[1:], stdout, stderr)
	}
	engine := fs.String("engine", "", "engine server program (default llama-server on PATH)")
	var engineArgs, seeds listFlag
	fs.Var(&engineArgs, "engine-arg", "extra argument for the engine (repeatable)")
	fs.Var(&seeds, "seed-dir", "directory of pre-seeded model files, used when their hash matches (repeatable)")
	cacheBudget := fs.Int64("cache-budget", 0, "bytes of fetched models to keep (0: no limit)")
	memBudget := fs.Int64("memory-budget", 0, "bytes models may use (default 75% of memory)")
	slots := fs.Int("slots", 4, "requests at once per model")
	idleAfter := fs.Duration("idle-after", 5*time.Minute, "laptop: serve after the person has been away this long")
	drainLimit := fs.Duration("drain-limit", 60*time.Second, "laptop: how long in-flight requests may finish when the person returns")
	ports := fs.String("engine-ports", "", "loopback port range for engines, LO-HI (default any free port)")
	grace := fs.Duration("unreachable-grace", 2*time.Minute, "keep models loaded this long while the coordinator cannot be reached")
	presence := fs.String("presence-file", "", "TEST ONLY: read presence from this file (active, idle or battery) instead of the system")
	level := fs.String("log-level", "info", "debug, info, warn or error")
	if subHelp(fs, agentUsage, args[1:], stdout) {
		return ExitOK
	}
	pos, err := parseFlags(fs, args[1:])
	if err != nil {
		return flagExit(err)
	}
	if len(pos) != 0 {
		fmt.Fprintln(stderr, agentUsage)
		return ExitUsage
	}
	for _, a := range engineArgs {
		switch strings.SplitN(a, "=", 2)[0] {
		case "-c", "--ctx-size", "-np", "--parallel":
			fmt.Fprintf(stderr, "songbird agent run: --engine-arg %s: the agent sets the engine's context and parallel requests itself, from pool.models[].context on the coordinator and --slots here\n", a)
			return ExitUsage
		}
	}
	if *engine == "" {
		p, err := exec.LookPath("llama-server")
		if err != nil {
			fmt.Fprintln(stderr, "songbird agent run: llama-server not found on PATH; give --engine")
			return ExitError
		}
		*engine = p
	}
	var pr [2]int
	if *ports != "" {
		lo, hi, ok := strings.Cut(*ports, "-")
		a, err1 := strconv.Atoi(lo)
		b, err2 := strconv.Atoi(hi)
		if !ok || err1 != nil || err2 != nil || a < 1 || b > 65535 || a > b {
			fmt.Fprintln(stderr, "songbird agent run: --engine-ports must be LO-HI")
			return ExitUsage
		}
		pr = [2]int{a, b}
	}
	logger := gateway.NewLogger(stderr, *level, "text")
	self, err := os.Executable()
	if err != nil {
		fmt.Fprintf(stderr, "songbird agent run: cannot find this program to start the engine guard: %v\n", err)
		return ExitError
	}
	guard := func(pgid int) *exec.Cmd { return exec.Command(self, "agent", guardMode, strconv.Itoa(pgid)) }
	o := agent.Options{
		DataDir:      *dataDir,
		Launcher:     agent.ExecLauncher{Path: *engine, Args: engineArgs, LogDir: *dataDir + "/logs", Guard: guard},
		Logger:       logger,
		Seeds:        seeds,
		CacheBudget:  *cacheBudget,
		MemoryBudget: *memBudget,
		Slots:        *slots,
		IdleAfter:    *idleAfter,
		DrainLimit:   *drainLimit,
		EnginePorts:  pr,

		UnreachableGrace: *grace,
	}
	if *presence != "" {
		logger.Warn("presence is read from a file: test and demonstration use only", "file", *presence)
		o.Presence = agent.FilePresence(*presence)
	}
	a, err := agent.New(o)
	if err != nil {
		fmt.Fprintf(stderr, "songbird agent run: %v\n", err)
		return ExitError
	}
	if err := a.Run(ctx); err != nil {
		if !errors.Is(err, agent.ErrRefused) { // that one was already explained
			logger.Error("agent stopped", "error", err)
		}
		return ExitError
	}
	return ExitOK
}

func agentJoin(ctx context.Context, fs *flag.FlagSet, dataDir *string, args []string, stdout, stderr io.Writer) int {
	coordinator := fs.String("coordinator", "", "coordinator address, host:port")
	token := fs.String("token", "", "one-time invite token")
	pin := fs.String("pin", "", "pin of the coordinator's authority, sha256:<hex>")
	name := fs.String("name", "", "name for this machine")
	class := fs.String("class", wire.ClassServer, "server (always serves) or laptop (serves only while its person is away)")
	if subHelp(fs, agentUsage, args, stdout) {
		return ExitOK
	}
	pos, err := parseFlags(fs, args)
	if err != nil {
		return flagExit(err)
	}
	if len(pos) != 0 || *coordinator == "" || *token == "" || !strings.HasPrefix(*pin, "sha256:") {
		fmt.Fprintln(stderr, agentUsage)
		return ExitUsage
	}
	jctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	st, err := agent.Join(jctx, agent.JoinOptions{Coordinator: *coordinator, Token: *token, Pin: *pin, DataDir: *dataDir, Name: *name, Class: *class})
	if err != nil {
		fmt.Fprintf(stderr, "songbird agent join: %v\n", err)
		return ExitError
	}
	fmt.Fprintf(stdout, "joined as %s; start it with: songbird agent run --data-dir %s\n", st.MachineID, *dataDir)
	return ExitOK
}
