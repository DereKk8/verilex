// Package cli exposes the verilex command line with explicit output streams.
package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/DereKk8/verilex/internal/dictionary"
	"github.com/DereKk8/verilex/internal/index"
	"github.com/DereKk8/verilex/internal/lifecycle"
	"github.com/DereKk8/verilex/internal/report"
	"github.com/DereKk8/verilex/internal/runner"
	"github.com/DereKk8/verilex/internal/ticket"
	"github.com/DereKk8/verilex/internal/usage"
	"github.com/DereKk8/verilex/internal/verdict"
)

const usageText = "usage: verilex [-h] [--project PROJECT] {run,plan,stale,ticket,words,claims,index,runs,usage,cleanup,new,onboard,propose,admit,gap,check} ...\n"

type options struct {
	project, command, operand, verdict, from, ticket, intent, sameAs string
	implements, changed, operands, claims, named                     []string
	keep, fresh, json, distinct, noChain                             bool
	change, miss                                                     string
	tokens                                                           *usage.Tokens
	estimated                                                        bool
	capture                                                          *usageCapture
}

func Main(argv []string, out, stderr io.Writer) int {
	args, help, err := parse(argv)
	if help {
		printHelp(args.command, out)
		return 0
	}
	refuse := func(err error) int { fmt.Fprintf(stderr, "verilex: refused: %v\n", err); return 2 }
	if err != nil {
		fmt.Fprint(stderr, usageFor(args.command))
		name := "verilex"
		if args.command != "" {
			name += " " + args.command
		}
		fmt.Fprintf(stderr, "%s: error: %v\n", name, err)
		return 2
	}
	root, err := filepath.Abs(args.project)
	if err != nil {
		return refuse(err)
	}
	if resolved, err := filepath.EvalSymlinks(root); err == nil {
		root = resolved
	}
	if args.command == "usage" {
		return usageCommand(args, out, refuse)
	}
	if args.command == "new" {
		return scaffold(root, args, out, refuse)
	}
	project, err := dictionary.FindProject(root)
	if err != nil {
		return refuse(err)
	}
	if args.command == "run" {
		args.capture = newUsage(project, args)
	}
	switch args.command {
	case "propose", "admit", "gap", "check":
		return curate(project, args, out, refuse)
	case "onboard":
		return onboard(project, args, out, refuse)
	case "index":
		return lookup(project, args, out, refuse)
	case "runs":
		records, err := runner.LoadRuns(project)
		if err != nil {
			return refuse(err)
		}
		type runRow struct {
			Run     string `json:"run"`
			Verdict string `json:"verdict"`
			Warning string `json:"warning,omitempty"`
			Cleanup string `json:"cleanup"`
			Chain   string `json:"chain"`
		}
		rows := []runRow{}
		for _, record := range records {
			status := "running"
			if record.Verdict != nil {
				status = string(*record.Verdict)
			} else if !runner.Running(project, record.Run) {
				status = "died"
			}
			rows = append(rows, runRow{record.Run, status, record.Warning, record.Cleanup, record.Chain})
		}
		if args.json {
			if err = encode(out, rows); err != nil {
				return refuse(err)
			}
			return 0
		}
		for _, row := range rows {
			fmt.Fprintf(out, "%s  %s  cleanup=%s  %s", row.Run, row.Verdict, row.Cleanup, row.Chain)
			if row.Warning != "" {
				fmt.Fprintf(out, "  warning: %s", row.Warning)
			}
			fmt.Fprintln(out)
		}
		return 0
	case "cleanup":
		return cleanup(project, args.operand, out, refuse)
	case "claims":
		return claims(project, args.json, out, refuse)
	case "stale":
		return stale(project, out, refuse)
	case "ticket":
		args.ticket = args.operand
	}
	var resolved *ticket.Ticket
	if args.ticket != "" {
		t, err := ticket.Resolve(args.ticket, ticket.Sources{Project: ticket.ProjectFile(project.Dir()), User: ticket.UserFile()})
		if err != nil {
			return refuse(err)
		}
		resolved = &t
	}
	if args.command == "ticket" {
		if args.json {
			if err = encode(out, resolved); err != nil {
				return refuse(err)
			}
		} else {
			report.Ticket(*resolved, out)
		}
		return 0
	}
	words, err := lifecycle.LoadWords(project)
	if err != nil {
		return refuse(err)
	}
	if args.command == "words" {
		for _, word := range words {
			fmt.Fprintln(out, strings.TrimSpace(word.Name+" "+strings.Join(word.Args, " ")))
			fmt.Fprintf(out, "  promise:  %s\n", word.Promise)
			if word.Claim != nil {
				fmt.Fprintf(out, "  claim:    %s via %s\n", word.Proves(), word.Entry)
			}
			fmt.Fprintf(out, "  requires: %s  provides: %s\n", states(word.Requires), states(word.Provides))
			status, err := lifecycle.StatusOf(project, word)
			if err != nil {
				return refuse(err)
			}
			fmt.Fprintf(out, "  status:   %s\n", status.State)
		}
		return 0
	}
	if (args.command == "plan" || args.command == "run") && args.operand == "" {
		return claimSurface(project, words, args, resolved, out, stderr, refuse)
	}
	steps, err := dictionary.ParseChain(args.operand, words)
	if err != nil {
		return refuse(err)
	}
	if err = dictionary.CheckOrder(steps); err != nil {
		return refuse(err)
	}
	opts := runner.Options{Keep: args.keep, Fresh: args.fresh, Continue: args.from, Ticket: resolved}
	if len(args.changed) > 0 {
		ix, err := index.Build(project)
		if err != nil {
			return refuse(err)
		}
		opts.ForceLive = ix.ForcedLive(project, steps, args.changed)
	}
	plan, err := runner.Decide(project, steps, opts)
	if err != nil {
		return refuse(err)
	}
	if args.command == "plan" {
		if args.json {
			if err = encode(out, plan); err != nil {
				return refuse(err)
			}
		} else {
			report.Plan(plan, out)
		}
		return 0
	}
	run, err := runner.New(project, args.operand, steps)
	if err != nil {
		return refuse(err)
	}
	args.capture.begin(run.Snapshot(), stderr)
	record, runErr := run.Execute(plan, opts)
	defer func() { args.capture.finish(record, stderr) }()
	if refused := (runner.Refused{}); errors.As(runErr, &refused) {
		return refuse(refused.Err)
	}
	if len(args.changed) > 0 {
		if err = coverChain(project, args.operand, steps, &record, args.changed, runErr == nil); err != nil {
			return refuse(err)
		}
	}
	if args.json {
		if err = encode(out, record); err != nil {
			return refuse(err)
		}
	} else {
		report.Human(record, out)
	}
	if runErr != nil {
		fmt.Fprintf(stderr, "verilex: %v\n", runErr)
		return 2
	}
	if record.Verdict == nil {
		return verdict.Inconclusive.ExitCode()
	}
	return record.Verdict.ExitCode()
}

func encode(out io.Writer, value any) error {
	encoder := json.NewEncoder(out)
	encoder.SetIndent("", "  ")
	encoder.SetEscapeHTML(false)
	return encoder.Encode(value)
}

// command describes one subcommand's operand and flags.
type command struct {
	operand, usage, help string
	flags                []string // boolean flags
	values               []string // flags taking a value
}

// optional lists, for a command without a required operand, the positional operands it may take, in order.
var optional = map[string][]string{"index": {"claim", "word"}, "usage": {"RUN"}}

var commands = map[string]command{
	"run":     {"chain", "[--keep] [--fresh] [--no-chain] [--continue RUN] [--ticket FILE] [--claim CLAIM ...] [--named CLAIM ...] [--changed CHANGE ...] [--tokens N] [--estimated] [--change REF] [--json] [chain]", "run a chain, or the chain planned from claims and a diff", []string{"--keep", "--fresh", "--no-chain", "--json", "--estimated"}, []string{"--continue", "--ticket", "--claim", "--named", "--changed", "--tokens", "--change"}},
	"plan":    {"chain", "[--no-chain] [--continue RUN] [--ticket FILE] [--claim CLAIM ...] [--named CLAIM ...] [--changed CHANGE ...] [--json] [chain]", "show whether a chain would be skipped, or plan claims and a diff, running nothing", []string{"--no-chain", "--json"}, []string{"--continue", "--ticket", "--claim", "--named", "--changed"}},
	"stale":   {"", "", "list claims whose planned proof would not be skipped, running and writing nothing", nil, nil},
	"ticket":  {"file", "[--json] file", "validate a run ticket and resolve its profile and defaults", []string{"--json"}, nil},
	"words":   {"", "", "list the dictionary and each word's lifecycle status", nil, nil},
	"claims":  {"", "[--json]", "list each claim's current version, the words that prove it, and any review it needs", []string{"--json"}, nil},
	"index":   {"", "[--intent TEXT | --changed FILE ...] [--json] [claim [word]]", "show the product's active claims, one claim's words, or one word's run details; or look claims up by intent or by changed files", []string{"--json"}, []string{"--intent", "--changed"}},
	"runs":    {"", "[--json]", "list this project's runs and any instance still alive", []string{"--json"}, nil},
	"usage":   {"", "[--json] [RUN --tokens N [--estimated] | RUN --miss REVIEW]", "read the durable usage ledger, or attach caller tokens or a later review miss", []string{"--json", "--estimated"}, []string{"--tokens", "--miss"}},
	"cleanup": {"run", "run", "tear down a kept run's instance", nil, nil},
	"new":     {"word", "--implements REF [--implements REF ...] word", "scaffold a provisional word", nil, []string{"--implements"}},
	"onboard": {"word", "[--same-as CLAIM | --distinct] [--json] word", "onboard a word that proves a claim: group it under its claim, gate its correctness, record the decision; or answer its open grouping question", []string{"--distinct", "--json"}, []string{"--same-as"}},
	"propose": {"word", "word", "build a curator packet for a word used in two runs", nil, nil},
	"admit":   {"word", "--verdict FILE word", "record an outside curator's admit or reject verdict", nil, []string{"--verdict"}},
	"gap":     {"description", "description", "record a product moment the feature map has no section for", nil, nil},
	"check":   {"", "", "report admitted words whose files, claim or feature-map sections changed (drift-suspect)", nil, nil},
}

var order = []string{"run", "plan", "stale", "ticket", "words", "claims", "index", "runs", "usage", "cleanup", "new", "onboard", "propose", "admit", "gap", "check"}

func parse(argv []string) (options, bool, error) {
	cwd, err := os.Getwd()
	if err != nil {
		return options{}, false, err
	}
	o := options{project: cwd}
	for len(argv) > 0 && strings.HasPrefix(argv[0], "-") {
		arg := argv[0]
		argv = argv[1:]
		if arg == "-h" || arg == "--help" {
			return o, true, nil
		}
		if strings.HasPrefix(arg, "--project=") {
			o.project = strings.TrimPrefix(arg, "--project=")
			continue
		}
		if arg == "--project" && len(argv) > 0 {
			o.project = argv[0]
			argv = argv[1:]
			continue
		}
		if arg == "--project" {
			return o, false, fmt.Errorf("argument --project: expected one argument")
		}
		return o, false, fmt.Errorf("unrecognized arguments: %s", arg)
	}
	if len(argv) == 0 {
		return o, false, fmt.Errorf("the following arguments are required: command")
	}
	o.command = argv[0]
	argv = argv[1:]
	spec, ok := commands[o.command]
	if !ok {
		name := o.command
		o.command = ""
		return o, false, fmt.Errorf("argument command: invalid choice: '%s' (choose from '%s')", name, strings.Join(order, "', '"))
	}
	pos := []string{}
	literal := false
	for i := 0; i < len(argv); i++ {
		arg := argv[i]
		if !literal && arg == "--" {
			literal = true
			continue
		}
		if !literal && (arg == "-h" || arg == "--help") {
			return o, true, nil
		}
		if !literal && slices.Contains(spec.flags, arg) {
			o.keep = o.keep || arg == "--keep"
			o.fresh = o.fresh || arg == "--fresh"
			o.json = o.json || arg == "--json"
			o.distinct = o.distinct || arg == "--distinct"
			o.noChain = o.noChain || arg == "--no-chain"
			o.estimated = o.estimated || arg == "--estimated"
			continue
		}
		if name, value, inline := strings.Cut(arg, "="); !literal && slices.Contains(spec.values, name) {
			if !inline {
				if i+1 == len(argv) {
					return o, false, fmt.Errorf("argument %s: expected one argument", name)
				}
				i++
				value = argv[i]
			}
			switch name {
			case "--tokens":
				count, err := strconv.ParseInt(value, 10, 64)
				if err != nil || count < 0 {
					return o, false, fmt.Errorf("--tokens needs a nonnegative integer")
				}
				o.tokens = &usage.Tokens{Count: count}
			case "--change":
				o.change = value
			case "--miss":
				if strings.TrimSpace(value) == "" {
					return o, false, fmt.Errorf("--miss needs a nonempty review reference or finding")
				}
				o.miss = value
			case "--implements":
				o.implements = append(o.implements, value)
			case "--changed":
				o.changed = append(o.changed, value)
			case "--claim":
				o.claims = append(o.claims, value)
			case "--named":
				o.named = append(o.named, value)
			case "--intent":
				if strings.TrimSpace(value) == "" {
					return o, false, fmt.Errorf("--intent needs text that says what to prove")
				}
				o.intent = value
			case "--same-as":
				o.sameAs = value
			case "--continue":
				o.from = value
			case "--ticket":
				if value == "" {
					return o, false, fmt.Errorf("argument --ticket: expected a ticket file")
				}
				o.ticket = value
			default:
				o.verdict = value
			}
			continue
		}
		if !literal && strings.HasPrefix(arg, "-") && arg != "-" {
			return o, false, fmt.Errorf("unrecognized arguments: %s", arg)
		}
		pos = append(pos, arg)
	}
	if o.estimated && o.tokens == nil {
		return o, false, fmt.Errorf("--estimated needs --tokens")
	}
	if o.tokens != nil {
		o.tokens.Estimated = o.estimated
	}
	if o.command == "usage" && len(pos) == 0 && (o.tokens != nil || o.miss != "") {
		return o, false, fmt.Errorf("caller data needs a RUN id")
	}
	if o.command == "plan" || o.command == "run" {
		if len(pos) > 1 {
			return o, false, fmt.Errorf("unrecognized arguments: %s", strings.Join(pos[1:], " "))
		}
		// --no-chain lets a caller allow only claim plans: any chain argument, an empty one too, is
		// refused here, before anything runs or any run record is written.
		if o.noChain && len(pos) == 1 {
			return o, false, fmt.Errorf("--no-chain refuses a chain argument, an empty one too; pass --claim, --named or --changed")
		}
		if len(pos) == 1 {
			o.operand = pos[0]
		}
		if o.operand != "" && (len(o.claims) > 0 || len(o.named) > 0) {
			return o, false, fmt.Errorf("pass a chain, or claims and a diff, not both")
		}
		if o.operand == "" && len(o.claims) == 0 && len(o.named) == 0 && len(o.changed) == 0 {
			if o.noChain {
				return o, false, fmt.Errorf("--no-chain needs --claim, --named or --changed")
			}
			return o, false, fmt.Errorf("the following arguments are required: %s", spec.operand)
		}
		return o, false, nil
	}
	if names := optional[o.command]; len(names) > 0 {
		if len(pos) > len(names) {
			return o, false, fmt.Errorf("unrecognized arguments: %s", strings.Join(pos[len(names):], " "))
		}
		o.operands = pos
		return o, false, nil
	}
	n := 0
	if spec.operand != "" {
		n = 1
	}
	if len(pos) != n {
		if len(pos) == 0 && n == 1 {
			return o, false, fmt.Errorf("the following arguments are required: %s", spec.operand)
		}
		return o, false, fmt.Errorf("unrecognized arguments: %s", strings.Join(pos[n:], " "))
	}
	if n == 1 {
		o.operand = pos[0]
	}
	if o.command == "admit" && o.verdict == "" {
		return o, false, fmt.Errorf("the following arguments are required: --verdict")
	}
	return o, false, nil
}

func usageFor(name string) string {
	spec, ok := commands[name]
	if !ok {
		return usageText
	}
	return strings.TrimSpace("usage: verilex "+name+" [-h] "+spec.usage) + "\n"
}

func printHelp(name string, out io.Writer) {
	fmt.Fprint(out, usageFor(name))
	spec, ok := commands[name]
	if !ok {
		fmt.Fprintf(out, "\nverilex command line.\n\npositional arguments:\n  {%s}\n", strings.Join(order, ","))
		for _, c := range order {
			fmt.Fprintf(out, "    %-20s%s\n", c, commands[c].help)
		}
		fmt.Fprint(out, "\noptions:\n  -h, --help            show this help message and exit\n  --project PROJECT     product checkout (default: cwd)\n")
		fmt.Fprint(out, "\nenvironment:\n  VERILEX_HOME          state path for runs, ledger and usage (default: ~/.local/state/verilex)\n")
		return
	}
	fmt.Fprintf(out, "\n%s\n", spec.help)
	if spec.operand != "" {
		fmt.Fprintf(out, "\npositional arguments:\n  %s\n", spec.operand)
	}
	if names := optional[name]; len(names) > 0 {
		fmt.Fprintf(out, "\npositional arguments:\n  %s\n", strings.Join(names, " "))
	}
	fmt.Fprint(out, "\noptions:\n  -h, --help  show this help message and exit\n")
	for _, flag := range append(append([]string{}, spec.flags...), spec.values...) {
		fmt.Fprintf(out, "  %s\n", flagHelp[flag])
	}
}

var flagHelp = map[string]string{
	"--tokens":     "--tokens N   caller-reported agent tokens; unknown when omitted",
	"--estimated":  "--estimated  mark caller tokens as an estimate",
	"--change":     "--change REF  caller's change reference for the usage ledger",
	"--miss":       "--miss REVIEW  later review reference or finding: only a green can be a miss",
	"--keep":       "--keep      skip cleanup; tear down later with `verilex cleanup`",
	"--fresh":      "--fresh     run live even when every proof stamp matches",
	"--no-chain":   "--no-chain  refuse a chain argument, an empty one too; plan only from --claim, --named and --changed",
	"--json":       "--json      print the complete record as JSON",
	"--continue":   "--continue RUN    use the instance RUN kept: run refreshes it, asks the doctor, then runs only the words it does not already prove",
	"--ticket":     "--ticket FILE     the run ticket: intent or diff, profile, harness, model, effort and budgets; see `verilex ticket`",
	"--implements": "--implements REF  the feature-map section the word implements, <skill>/<file>#<section>; repeatable",
	"--verdict":    "--verdict FILE    the curator's verdict JSON for the proposed packet",
	"--intent":     "--intent TEXT     find the claims that prove what TEXT describes",
	"--changed":    "--changed CHANGE  a diff entry: a file path, or config:<key>, image:<pin>, runbook:<ref>; repeatable",
	"--claim":      "--claim CLAIM     a claim derived from the intent; repeatable; named claims do not limit these",
	"--named":      "--named CLAIM     a claim the plan must include; repeatable; a floor, never a ceiling",
	"--same-as":    "--same-as CLAIM   answer an undecided word: its claim says the same as the grouped CLAIM",
	"--distinct":   "--distinct  answer an undecided word: its claim stays a claim of its own",
}

func cleanup(project dictionary.Project, id string, out io.Writer, refuse func(error) int) int {
	held, err := runner.Claim(project, id)
	if err != nil {
		return refuse(err)
	}
	defer held.Release()
	record := &held.Record
	if record.Cleanup == "done" {
		fmt.Fprintf(out, "verilex: %s was already cleaned up\n", id)
		return 0
	}
	if record.Cleanup == "continued" {
		return refuse(fmt.Errorf("%s was continued by %s; clean up that run instead", id, record.ContinuedBy))
	}
	if record.Cleanup == "none" {
		fmt.Fprintf(out, "verilex: %s launched nothing; it relied on stamps\n", id)
		return 0
	}
	before := record.Verdict
	if err = held.Cleanup(project); err != nil {
		return refuse(err)
	}
	// Tearing the instance down can show that the run's evidence is not to be trusted, such as a
	// secret a process the run left behind wrote after verilex scanned it. A late leak this or an
	// interrupted earlier cleanup found is reported even when the run was already inconclusive.
	if record.Verdict != nil && *record.Verdict == verdict.Inconclusive && (before == nil || *before != verdict.Inconclusive || record.Late != "") && record.Reason != nil {
		fmt.Fprintf(out, "cleanup: %s; %s is now inconclusive: %s\n", record.Cleanup, id, *record.Reason)
		return 2
	}
	fmt.Fprintf(out, "cleanup: %s\n", record.Cleanup)
	if record.Cleanup == "done" {
		return 0
	}
	return 2
}

func states(values []string) string {
	if len(values) == 0 {
		return "-"
	}
	return strings.Join(values, ", ")
}
