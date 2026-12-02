package sqlcheck

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
)

const (
	tabulaPkgPath    = "github.com/0xJean/tabula"
	planPkgPath      = "github.com/0xJean/tabula/plan"
	txcorePkgPath    = "github.com/0xJean/tabula/txcore"
	stdsqlPkgPath    = "github.com/0xJean/tabula/stdsql"
	pgxdriverPkgPath = "github.com/0xJean/tabula/pgxdriver"
)

type SQLMethod struct {
	Receiver, Method string
	Argument         int
}

type SQLRoutineMethod struct {
	Receiver     string
	Method       string
	NameArgument int
	ArgsArgument int
	Schema       string `json:",omitempty"`
	SetReturning bool   `json:",omitempty"`
}

type CallTarget struct {
	Package  string
	Receiver string `json:",omitempty"`
	Name     string
	Field    bool   `json:",omitempty"`
	Category string `json:",omitempty"`
}

type CallSite struct {
	Package  string
	File     string
	Line     int
	Symbol   string
	Category string `json:",omitempty"`
	Escaped  bool   `json:",omitempty"`
}

func DefaultSecurityCallTargets() []CallTarget {
	return []CallTarget{
		{Package: tabulaPkgPath, Name: "NewSessionKey", Category: "session_key"},
		{Package: tabulaPkgPath, Receiver: tabulaPkgPath + ".Registry", Name: "Seal", Category: "registry_seal"},
		{Package: tabulaPkgPath, Receiver: tabulaPkgPath + ".SessionKey", Name: "Sign", Category: "session_sign"},
		{Package: tabulaPkgPath, Name: "WithoutTransaction", Category: "tx_escape"},
		{Package: tabulaPkgPath, Name: "MarkTransaction", Category: "tx_marker"},
		{Package: tabulaPkgPath, Name: "InTransaction", Category: "tx_marker"},
		{Package: txcorePkgPath, Name: "NewSession", Category: "unsealed_session"},
		{Package: txcorePkgPath, Receiver: txcorePkgPath + ".Runner", Name: "WithinRawWith", Category: "raw_tx"},
		{Package: txcorePkgPath, Receiver: txcorePkgPath + ".RunnerOptions", Name: "ExposeTx", Field: true, Category: "raw_tx"},
		{Package: stdsqlPkgPath, Name: "NewRunner", Category: "runner_factory"},
		{Package: stdsqlPkgPath, Name: "DirectSessionKey", Category: "direct_factory"},
		{Package: stdsqlPkgPath, Name: "NewSession", Category: "unsealed_session"},
		{Package: stdsqlPkgPath, Receiver: stdsqlPkgPath + ".Runner", Name: "WithinRaw", Category: "raw_tx"},
		{Package: stdsqlPkgPath, Receiver: stdsqlPkgPath + ".Runner", Name: "WithinRawOptions", Category: "raw_tx"},
		{Package: stdsqlPkgPath, Receiver: stdsqlPkgPath + ".RawSession", Name: "Tx", Category: "raw_tx"},
		{Package: stdsqlPkgPath, Receiver: stdsqlPkgPath + ".RunnerOptions", Name: "ExposeTx", Field: true, Category: "raw_tx"},
		{Package: pgxdriverPkgPath, Name: "NewRunner", Category: "runner_factory"},
		{Package: pgxdriverPkgPath, Name: "DirectWithConfig", Category: "direct_factory"},
		{Package: pgxdriverPkgPath, Name: "NewSession", Category: "unsealed_session"},
		{Package: pgxdriverPkgPath, Receiver: pgxdriverPkgPath + ".Runner", Name: "WithinRaw", Category: "raw_tx"},
		{Package: pgxdriverPkgPath, Receiver: pgxdriverPkgPath + ".Runner", Name: "WithinRawTxOptions", Category: "raw_tx"},
		{Package: pgxdriverPkgPath, Receiver: pgxdriverPkgPath + ".RawSession", Name: "Tx", Category: "raw_tx"},
		{Package: pgxdriverPkgPath, Receiver: pgxdriverPkgPath + ".RunnerOptions", Name: "ExposeTx", Field: true, Category: "raw_tx"},
	}
}

type InventoryConfig struct {
	Dir                string
	Patterns           []string
	Tags               string
	Tests              bool
	Methods            []SQLMethod
	RoutineMethods     []SQLRoutineMethod `json:",omitempty"`
	Exceptions         map[string]string
	CallTargets        []CallTarget
	AuditSecurityCalls bool
}

type SQLSite struct {
	ID, File         string
	Line             int
	Receiver, Method string
	SQL              string `json:",omitempty"`
	QueryKey         string `json:",omitempty"`
	Definition       string `json:",omitempty"`
	NoFilter         bool   `json:",omitempty"`
	Kind             string `json:",omitempty"`
	Dynamic          bool   `json:",omitempty"`
	Exception        string `json:",omitempty"`
}

type SQLInventory struct {
	Sites     []SQLSite
	CallSites []CallSite `json:",omitempty"`
	Findings  []string
}

type buildPackage struct {
	ImportPath, Dir, Export string
	CompiledGoFiles         []string
	ForTest                 string
	DepOnly                 bool
	ImportMap               map[string]string
}

func CollectSQL(ctx context.Context, cfg InventoryConfig) (SQLInventory, error) {
	var out SQLInventory
	methods, err := compileSQLMethods(cfg.Methods, cfg.RoutineMethods)
	if err != nil {
		return out, err
	}
	allTargets := slices.Clone(cfg.CallTargets)
	if cfg.AuditSecurityCalls {
		allTargets = append(allTargets, DefaultSecurityCallTargets()...)
	}
	targets, err := compileCallTargets(allTargets)
	if err != nil {
		return out, err
	}
	root, err := filepath.Abs(cfg.Dir)
	if err != nil {
		return out, err
	}
	args := []string{"list", "-deps", "-export", "-compiled", "-json=ImportPath,Dir,Export,CompiledGoFiles,ForTest,DepOnly,ImportMap"}
	if cfg.Tests {
		args = append(args, "-test")
	}
	if cfg.Tags != "" {
		args = append(args, "-tags", cfg.Tags)
	}
	patterns := cfg.Patterns
	if len(patterns) == 0 {
		patterns = []string{"./..."}
	}
	for _, p := range patterns {
		if strings.HasPrefix(p, "-") {
			return out, fmt.Errorf("invalid package pattern %q", p)
		}
	}
	cmd := exec.CommandContext(ctx, "go", append(args, patterns...)...)
	cmd.Dir = root
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	output, err := cmd.Output()
	if err != nil {
		return out, fmt.Errorf("go list: %w: %s", err, stderr.String())
	}
	exports := map[string]string{}
	var selected []buildPackage
	dec := json.NewDecoder(bytes.NewReader(output))
	for dec.More() {
		var p buildPackage
		if err := dec.Decode(&p); err != nil {
			return out, err
		}
		exports[p.ImportPath] = p.Export
		if !p.DepOnly && len(p.CompiledGoFiles) > 0 {
			selected = append(selected, p)
		}
	}
	if len(selected) == 0 {
		return out, fmt.Errorf("no packages match %v", patterns)
	}
	seen := map[string]bool{}
	for _, p := range selected {
		sites, callSites, err := p.inventory(ctx, root, exports, methods, targets)
		if err != nil {
			return out, err
		}
		for _, site := range sites {
			reason, ok := cfg.Exceptions[site.ID]
			if ok && strings.TrimSpace(reason) == "" {
				return out, fmt.Errorf("exception %s needs a reason", site.ID)
			}
			site.Exception = reason
			seen[site.ID] = true
			if site.Dynamic && !ok {
				out.Findings = append(out.Findings, "unreviewed dynamic SQL: "+site.ID)
			}
			out.Sites = append(out.Sites, site)
		}
		out.CallSites = append(out.CallSites, callSites...)
	}
	for id := range cfg.Exceptions {
		if !seen[id] {
			out.Findings = append(out.Findings, "stale SQL exception: "+id)
		}
	}
	slices.SortFunc(out.Sites, func(a, b SQLSite) int { return strings.Compare(a.ID, b.ID) })
	slices.SortFunc(out.CallSites, func(a, b CallSite) int {
		if c := strings.Compare(a.File, b.File); c != 0 {
			return c
		}
		if a.Line != b.Line {
			return a.Line - b.Line
		}
		return strings.Compare(a.Symbol, b.Symbol)
	})
	slices.Sort(out.Findings)
	return out, nil
}

type compiledCallTargets struct {
	funcs   map[[2]string]CallTarget
	methods map[[2]string]CallTarget
	fields  map[[2]string]CallTarget
}

func compileCallTargets(list []CallTarget) (compiledCallTargets, error) {
	ct := compiledCallTargets{
		funcs:   map[[2]string]CallTarget{},
		methods: map[[2]string]CallTarget{},
		fields:  map[[2]string]CallTarget{},
	}
	for _, t := range list {
		if t.Name == "" {
			return ct, fmt.Errorf("invalid call target %+v: Name is required", t)
		}
		switch {
		case t.Field:
			if t.Receiver == "" {
				return ct, fmt.Errorf("invalid field call target %+v: Receiver is required", t)
			}
			ct.fields[[2]string{t.Receiver, t.Name}] = t
		case t.Receiver != "":
			ct.methods[[2]string{t.Receiver, t.Name}] = t
		default:
			if t.Package == "" {
				return ct, fmt.Errorf("invalid function call target %+v: Package is required", t)
			}
			ct.funcs[[2]string{t.Package, t.Name}] = t
		}
	}
	return ct, nil
}
