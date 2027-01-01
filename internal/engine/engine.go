// Package engine evaluates the effective rule set against a repository and
// its scopes, applies exceptions, and returns results. It knows nothing
// about output formats or the command line.
package engine

import (
	"context"
	"fmt"
	"maps"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/fleetlint/fleetlint/internal/artifacts"
	"github.com/fleetlint/fleetlint/internal/baseline"
	"github.com/fleetlint/fleetlint/internal/catalog"
	"github.com/fleetlint/fleetlint/internal/celenv"
	"github.com/fleetlint/fleetlint/internal/config"
	"github.com/fleetlint/fleetlint/internal/facts"
	"github.com/fleetlint/fleetlint/internal/model"
	"github.com/fleetlint/fleetlint/internal/repo"
	"github.com/fleetlint/fleetlint/internal/rules"
	"github.com/fleetlint/fleetlint/internal/stacks"
)

// Run is one evaluation of a repository.
type Run struct {
	Facts   facts.Facts
	Scopes  []ScopeRun
	Results []model.Result
	Config  *config.Effective
	// ScopeExceptions are exceptions declared by scopes or nested files, for reports.
	ScopeExceptions []model.Exception
	// Baseline describes the ratchet file, when one is configured.
	Baseline *BaselineInfo
	// Notes say what detection finds beyond the configured stacks and
	// artifacts: a pin replaces detection, so the configuration should
	// list them or leave them out knowingly.
	Notes []string
	// Project is the subproject the results are limited to (Options.Dir);
	// "" is the whole repository. Scopes lists every directory either way.
	Project string
}

// Reported is the name and the facts of what the results are about: the
// repository, or the one subproject they are limited to.
func (r *Run) Reported() (string, facts.Facts) {
	if r.Project != "" {
		for _, s := range r.Scopes {
			if s.Path == r.Project {
				return r.Facts.Name + "/" + path.Clean(s.Path), s.Facts
			}
		}
	}
	return r.Facts.Name, r.Facts
}

// BaselineInfo summarizes how the baseline applied to this run.
type BaselineInfo struct {
	Path    string `json:"path"`
	Exists  bool   `json:"exists"`
	Entries int    `json:"entries"`
	// Used is how many entries matched a current finding; Entries-Used is paid-off debt.
	Used int `json:"used"`
}

// ScopeRun records the facts of one scope (the root scope has Path "").
type ScopeRun struct {
	Path  string      `json:"path"`
	Facts facts.Facts `json:"facts"`
}

// Options tune an evaluation.
type Options struct {
	// Deep enables rules that execute repository code (make check, etc.).
	Deep bool
	// Now is injected for deterministic exception expiry in tests.
	Now time.Time
	// Visibility is what the forge reported for the repository, if anyone
	// asked; it is used when the repository itself does not say.
	Visibility facts.Visibility
	// Tier is what a fleet file sets; the configuration file wins over it.
	Tier int
	// Dir is the directory the run was started in, relative to the root.
	// Inside a subproject the results are that subproject's only; anywhere
	// else, and when empty, they are the whole repository's.
	Dir string
}

// Evaluate runs every applicable rule for the root and each configured scope.
func Evaluate(ctx context.Context, r *repo.Repo, eff *config.Effective) (*Run, error) {
	return EvaluateWith(ctx, r, eff, Options{})
}

// EvaluateWith is Evaluate with options.
func EvaluateWith(ctx context.Context, r *repo.Repo, eff *config.Effective, opts Options) (*Run, error) {
	ov := eff.ScopeFacts(config.Scope{})
	ov.DetectedVisibility = opts.Visibility
	ov.FleetTier = opts.Tier
	root := facts.Discover(r, ov)
	notes, err := detectArtifacts(ctx, r, &root, eff, ov.Artifacts)
	if err != nil {
		return nil, err
	}
	sub := resolveScopes(r, root, eff) //nolint:contextcheck // git runs under the repository's own bounded context
	run := &Run{Facts: root, Config: eff, Project: projectOf(opts.Dir, sub)}
	if run.Project == "" {
		run.Notes = slices.Concat(notes, scopeNotes(root.Members, eff.File.Scopes, sub), unreadNotes(r, sub)) //nolint:contextcheck // as above
	}
	scopes := make([]config.Scope, 0, 1+len(sub))
	scopes = append(scopes, config.Scope{Path: ""})
	scopes = append(scopes, sub...)
	hostsMembers := len(scopes) > 1 && len(root.Stacks) == 0
	for _, sc := range scopes {
		sr, f, sc, err := prepareScope(r, root, eff, sc, opts)
		if err != nil {
			return nil, err
		}
		sc.Exceptions = eff.RenameExceptions(sc.Exceptions, sc.Path+"/"+config.FileName)
		if err := eff.CheckExceptions(sc.Path+"/"+config.FileName, sc.Exceptions, now(opts)); err != nil {
			return nil, &config.InvalidError{Err: err}
		}
		run.Scopes = append(run.Scopes, ScopeRun{Path: sc.Path, Facts: f})
		if run.Project != "" && sc.Path != run.Project {
			continue // its configuration is validated, its rules are not run
		}
		run.Notes = append(run.Notes, stackNotes(sc.Path, f)...)
		run.ScopeExceptions = append(run.ScopeExceptions, sc.Exceptions...)
		results, err := evaluateScope(ctx, sr, f, eff, sc, hostsMembers, opts)
		if err != nil {
			return nil, err
		}
		run.Results = append(run.Results, results...)
	}
	if err := applyBaseline(run, r, eff); err != nil {
		return nil, err
	}
	return run, nil
}

// detectArtifacts fills the root's published artifacts from the catalog's
// definitions, or from the pinned list. Detection needs the rule environment
// (workflows, steps), so it runs after the other facts.
// detectArtifacts sets the root's artifacts from detection or the pin.
// With a pin, detection still runs, and what it finds beyond the pin is
// returned as notes; a detection error is a note too, since the pin is
// what the run goes by.
func detectArtifacts(ctx context.Context, r *repo.Repo, root *facts.Facts, eff *config.Effective, pinned *[]facts.Artifact) ([]string, error) {
	if len(eff.Artifacts) == 0 && pinned == nil {
		return nil, nil
	}
	env, err := celenv.New(ctx, r, *root, eff.Stacks...)
	if err != nil {
		return nil, err
	}
	found, err := artifacts.Detect(env, eff.Artifacts, pinned)
	if err != nil {
		return nil, err
	}
	root.Artifacts = found
	root.Sources["artifacts"] = facts.SourceDetected
	if pinned == nil {
		return nil, nil
	}
	root.Sources["artifacts"] = facts.SourceConfigured
	detected, err := artifacts.Detect(env, eff.Artifacts, nil)
	if err != nil {
		return []string{fmt.Sprintf("facts.artifacts is used as written; detection failed: %v", err)}, nil
	}
	return artifactNotes(found, detected), nil
}

// artifactNotes says which detected artifacts the pin does not cover: a
// kind and name the pin lacks, or a workflow it does not list for a named
// artifact. A pinned kind without a name covers every instance of the kind.
func artifactNotes(pinned, detected []facts.Artifact) []string {
	extra := UnlistedArtifacts(pinned, detected)
	if len(extra) == 0 {
		return nil
	}
	listed := "says nothing is published"
	if len(pinned) > 0 {
		names := make([]string, 0, len(pinned))
		for _, p := range pinned {
			names = append(names, p.String())
		}
		listed = "lists " + strings.Join(names, ", ")
	}
	return []string{fmt.Sprintf("facts.artifacts %s; detection also finds %s. List it there, or leave it out on purpose", listed, strings.Join(extra, ", "))}
}

// UnlistedArtifacts describes the detected artifacts, and the workflows of
// a named one, that the list does not cover.
func UnlistedArtifacts(pinned, detected []facts.Artifact) []string {
	var extra []string
	for _, d := range detected {
		p, ok := covering(pinned, d)
		switch {
		case !ok:
			extra = append(extra, d.String()+" ("+strings.Join(d.Workflows, ", ")+")")
		case p.Name != "":
			for _, w := range d.Workflows {
				if !slices.Contains(p.Workflows, w) {
					extra = append(extra, d.String()+" from "+w)
				}
			}
		}
	}
	return extra
}

func covering(pinned []facts.Artifact, d facts.Artifact) (facts.Artifact, bool) {
	for _, p := range pinned {
		if p.Kind == d.Kind && (p.Name == "" || p.Name == d.Name) {
			return p, true
		}
	}
	return facts.Artifact{}, false
}

// scopeNotes says which detected subprojects a configured list leaves out:
// the list replaces detection, so a project added later is not checked. An
// empty list turns subprojects off and is not second-guessed.
func scopeNotes(members []string, listed *[]config.Scope, checked []config.Scope) []string {
	if listed == nil || len(*listed) == 0 {
		return nil
	}
	var extra []string
	for _, m := range members {
		if !hasScope(checked, m) {
			extra = append(extra, m)
		}
	}
	if len(extra) == 0 {
		return nil
	}
	return []string{fmt.Sprintf("scopes: detection also finds the subprojects %s, which are not checked. List them there, or leave them out on purpose", strings.Join(extra, ", "))}
}

func hasScope(scopes []config.Scope, dir string) bool {
	return slices.ContainsFunc(scopes, func(sc config.Scope) bool { return path.Clean(sc.Path) == dir })
}

// projectOf is the path of the innermost subproject dir lies in, or "" when
// it belongs to the root project.
func projectOf(dir string, scopes []config.Scope) string {
	found, depth := "", 0
	for _, sc := range scopes {
		p := path.Clean(sc.Path)
		if (dir == p || strings.HasPrefix(dir, p+"/")) && len(p) > depth {
			found, depth = sc.Path, len(p)
		}
	}
	return found
}

// unreadNotes names the nested configuration files that apply to nothing:
// `scopes: []` turns subprojects off, or the directory cannot declare one.
func unreadNotes(r *repo.Repo, scopes []config.Scope) []string {
	var out []string
	for _, f := range r.Glob("**/" + config.FileName) {
		dir := path.Dir(f)
		if dir == "." || facts.InNotProject(dir) || hasScope(scopes, dir) {
			continue
		}
		out = append(out, fmt.Sprintf("%s is not read: %s is not checked as a subproject. List it under scopes, or remove the file", f, dir))
	}
	return out
}

// stackNotes says which detected stacks a directory's configured list
// leaves out.
func stackNotes(scope string, f facts.Facts) []string {
	if f.Sources["stacks"] != facts.SourceConfigured {
		return nil
	}
	var extra []string
	for _, s := range f.DetectedStacks {
		if !slices.Contains(f.Stacks, s) {
			extra = append(extra, s)
		}
	}
	if len(extra) == 0 {
		return nil
	}
	if scope == "" {
		scope = "."
	}
	return []string{fmt.Sprintf("scopes %s: stacks [%s] are configured; detection also finds %s. List it there, or leave it out on purpose", scope, strings.Join(f.Stacks, ", "), strings.Join(extra, ", "))}
}

func applyBaseline(run *Run, r *repo.Repo, eff *config.Effective) error {
	path := eff.File.Baseline
	if path == "" {
		if !r.Has(baseline.DefaultFile) {
			return nil
		}
		path = baseline.DefaultFile
	}
	b, exists, err := baseline.Load(r, path)
	if err != nil {
		return err
	}
	info := &BaselineInfo{Path: path, Exists: exists, Entries: b.Len()}
	if exists {
		info.Used = b.Apply(run.Results)
	}
	if run.Project != "" {
		return nil // the other projects' entries would count as paid off
	}
	run.Baseline = info
	return nil
}

// prepareScope resolves a scope's repository view, nested config and facts.
func prepareScope(r *repo.Repo, root facts.Facts, eff *config.Effective, sc config.Scope, opts Options) (*repo.Repo, facts.Facts, config.Scope, error) {
	if sc.Path == "" {
		return r, root, sc, nil
	}
	sr, err := r.Scoped(sc.Path)
	if err != nil {
		return nil, facts.Facts{}, sc, err
	}
	nested, err := eff.LoadNested(r.Root, sc.Path, now(opts))
	if err != nil {
		return nil, facts.Facts{}, sc, &config.InvalidError{Err: err}
	}
	if sc, err = mergeNested(sc, nested, filepath.Base(eff.Path)); err != nil {
		return nil, facts.Facts{}, sc, &config.InvalidError{Err: err}
	}
	return sr, scopeFacts(sr, root, eff, sc, opts), sc, nil
}

func scopeFacts(sr *repo.Repo, root facts.Facts, eff *config.Effective, sc config.Scope, opts Options) facts.Facts {
	ov := eff.ScopeFacts(sc)
	ov.DetectedVisibility = opts.Visibility
	ov.FleetTier = opts.Tier
	f := facts.Discover(sr, ov)
	f.Artifacts = root.Artifacts // what the repository publishes is decided at the root
	inheritTier(&f, root)
	return f
}

// Subproject is what the root configuration alone says about a directory,
// whatever its own file says: its entry under scopes (only the path when it
// has none) and its facts. ok is false when a nested file there would not
// be read.
func Subproject(r *repo.Repo, eff *config.Effective, dir string) (sc config.Scope, f facts.Facts, ok bool, err error) {
	root := facts.Discover(r, eff.ScopeFacts(config.Scope{}))
	sc = config.Scope{Path: dir}
	scopes := resolveScopes(r, root, eff)
	switch i := slices.IndexFunc(scopes, func(s config.Scope) bool { return path.Clean(s.Path) == dir }); {
	case i >= 0:
		sc = scopes[i]
	case scopesOff(eff) || !facts.CanBeProject(r, dir):
		return sc, facts.Facts{}, false, nil
	}
	sr, err := r.Scoped(dir)
	if err != nil {
		return sc, facts.Facts{}, false, err
	}
	return sc, scopeFacts(sr, root, eff, sc, Options{}), true, nil
}

func scopesOff(eff *config.Effective) bool {
	return eff.File.Scopes != nil && len(*eff.File.Scopes) == 0
}

// inheritTier gives a scope whose tier nobody set the repository's when
// that is more serious: workflows and releases live at the root, so a
// member of a released repository would otherwise count as an experiment.
func inheritTier(f *facts.Facts, root facts.Facts) {
	if src := f.Sources["tier"]; (src != facts.SourceDefault && src != facts.SourceInferred) || root.Tier >= f.Tier {
		return
	}
	f.Tier, f.Sources["tier"], f.TierReason = root.Tier, root.Sources["tier"], ""
	if root.TierReason != "" {
		f.TierReason = "the repository (" + root.TierReason + ")"
	}
}

func now(opts Options) time.Time {
	if opts.Now.IsZero() {
		return time.Now()
	}
	return opts.Now
}

// mergeNested folds a scope's own .fleetlint.yaml into the scope. The two
// add up: a setting both make is an error, since either could be the one
// its author expects to hold. rootFile is the root configuration's name.
func mergeNested(sc config.Scope, n *config.Nested, rootFile string) (config.Scope, error) {
	if n == nil {
		return sc, nil
	}
	var twice []string
	both := func(name string, root, nested bool) bool {
		if root && nested {
			twice = append(twice, name)
		}
		return nested
	}
	if both("facts.tier", sc.Facts.Tier != 0, n.Facts.Tier != 0) {
		sc.Facts.Tier = n.Facts.Tier
	}
	if both("stacks", len(sc.Stacks) > 0, len(n.Facts.Stacks) > 0) {
		sc.Stacks = n.Facts.Stacks
	}
	if both("taskrunner", sc.TaskRunner != "", n.Facts.TaskRunner != "") {
		sc.TaskRunner = n.Facts.TaskRunner
	}
	// A copy: the scope's map is the configuration's, which fleet mode
	// evaluates more than once.
	overrides := make(map[string]catalog.Override, len(sc.Overrides)+len(n.Overrides))
	maps.Copy(overrides, sc.Overrides)
	for _, id := range slices.Sorted(maps.Keys(n.Overrides)) {
		_, inRoot := sc.Overrides[id]
		both("overrides."+id, inRoot, true)
		overrides[id] = n.Overrides[id]
	}
	sc.Overrides = overrides
	sc.Exceptions = slices.Concat(sc.Exceptions, n.Exceptions)
	if len(twice) > 0 {
		return sc, fmt.Errorf("%s/%s: also set for this directory under scopes in %s: %s. Keep each in one of the two files",
			path.Clean(sc.Path), config.FileName, rootFile, strings.Join(twice, ", "))
	}
	return sc, nil
}

// resolveScopes returns the subprojects a run checks: the configured
// scopes, or the discovered members when the configuration does not mention
// scopes, and every directory that declares itself with a nested file.
// `scopes: []` turns them all off.
func resolveScopes(r *repo.Repo, root facts.Facts, eff *config.Effective) []config.Scope {
	if scopesOff(eff) {
		return nil
	}
	var out []config.Scope
	if eff.File.Scopes != nil {
		out = slices.Clone(*eff.File.Scopes)
	} else {
		for _, m := range root.Members {
			out = append(out, config.Scope{Path: m})
		}
	}
	for _, f := range r.Glob("**/" + config.FileName) {
		// The index still has a file deleted from the working tree.
		if dir := path.Dir(f); dir != "." && !hasScope(out, dir) && r.Has(f) && facts.CanBeProject(r, dir) {
			out = append(out, config.Scope{Path: dir})
		}
	}
	return out
}

func evaluateScope(ctx context.Context, r *repo.Repo, f facts.Facts, eff *config.Effective, sc config.Scope, hostsMembers bool, opts Options) ([]model.Result, error) {
	env, err := celenv.New(ctx, r, f, eff.Stacks...)
	if err != nil {
		return nil, err
	}
	rulesInScope := eff.Rules
	if sc.Path != "" && len(sc.Overrides) > 0 {
		if rulesInScope, err = eff.ScopeRules(sc.Path, sc.Overrides); err != nil {
			return nil, &config.InvalidError{Err: err}
		}
	}
	exceptions := append(append([]model.Exception{}, eff.Exceptions...), sc.Exceptions...)
	caps := capabilitiesOf(rulesInScope)
	results := make([]model.Result, 0, len(rulesInScope))
	for _, rule := range rulesInScope {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if !rule.AppliesInScope(sc.Path, hostsMembers) {
			continue
		}
		if rule.Kind == model.KindCapability {
			if res, ok := capabilityGap(env, rule, f, caps); ok {
				res.Scope = sc.Path
				results = append(results, res)
			}
			continue
		}
		res := evaluateRule(ctx, env, r, f, rule, opts, caps)
		res.Scope = sc.Path
		applyExceptions(&res, exceptions)
		results = append(results, res)
	}
	combineAny(results)
	return results, nil
}

// combineAny settles the capabilities whose implementations combine with
// `any`: once one implementation passes in the scope, the others that
// failed pass too, naming the one that carried it. Errors stay errors.
func combineAny(results []model.Result) {
	carried := map[string]string{}
	for _, res := range results {
		if res.Rule.Combine == model.CombineAny && res.Status == model.StatusPass {
			if _, ok := carried[res.Rule.Capability]; !ok {
				carried[res.Rule.Capability] = res.Rule.ID
			}
		}
	}
	for i := range results {
		res := &results[i]
		by, ok := carried[res.Rule.Capability]
		if !ok || res.Rule.Combine != model.CombineAny || res.Status != model.StatusFail {
			continue
		}
		res.Status, res.Severity, res.Findings = model.StatusPass, res.Rule.Severity, nil
		res.Evidence = "satisfied by " + by + " (combine: any)"
	}
}

func evaluateRule(ctx context.Context, env *celenv.Env, r *repo.Repo, f facts.Facts, rule model.Rule, opts Options, caps capabilities) model.Result {
	res := model.Result{Rule: rule, Severity: rule.Severity, Status: model.StatusPass}
	na, why, whenErr := notApplicable(env, f, rule, caps)
	if whenErr != nil {
		res.Status, res.Err = model.StatusError, whenErr.Error()
		return res
	}
	if na {
		res.Status, res.Evidence = model.StatusNotApplicable, why
		return res
	}
	if executesCode(rule) && !opts.Deep {
		res.Status, res.Evidence = model.StatusNotApplicable, "needs --deep (executes repository code)"
		return res
	}
	ev := evaluation{ctx: ctx, env: env, repo: r, facts: f, rule: rule, caps: caps}
	var (
		out     outcome
		skipped bool
		err     error
	)
	if ev.perArtifact() {
		out, skipped, err = ev.eachArtifact()
	} else {
		out, err = ev.once(env)
	}
	switch {
	case err != nil:
		res.Status, res.Err = model.StatusError, err.Error()
		return res
	case skipped:
		res.Status, res.Evidence = model.StatusNotApplicable, "when: "+rule.When
		return res
	}
	res.Findings, res.Evidence, res.Severity = out.findings, out.evidence, out.severity(rule)
	if len(out.findings) > 0 {
		res.Status = model.StatusFail
	}
	return res
}

// evaluation is one rule's evaluation in one scope.
type evaluation struct {
	ctx   context.Context
	env   *celenv.Env
	repo  *repo.Repo
	facts facts.Facts
	rule  model.Rule
	caps  capabilities
}

// outcome is what evaluating a rule yielded: its findings, the evidence of
// a pass, and the partial that matched when the findings come from one.
type outcome struct {
	findings []model.Finding
	evidence string
	partial  *model.Partial
}

// severity is the rule's, or the partial's when the findings come from a
// partial match only.
func (o outcome) severity(rule model.Rule) model.Severity {
	if o.partial != nil && len(o.findings) > 0 {
		return o.partial.Severity
	}
	return rule.Severity
}

// perArtifact says whether the rule runs once per published artifact: an
// implementation keyed by artifact whose kind is published, written in
// CEL. A Go or command rule cannot read `artifact` and runs once.
func (ev evaluation) perArtifact() bool {
	return perArtifact(ev.facts, ev.rule)
}

func perArtifact(f facts.Facts, rule model.Rule) bool {
	celRule := rule.Kind == model.KindExpr || rule.Kind == model.KindOutcome
	return celRule && rule.Artifact != "" && len(f.ArtifactInstances(rule.Artifact)) > 0
}

// once evaluates the rule in env and anchors its pathless findings.
func (ev evaluation) once(env *celenv.Env) (outcome, error) {
	out, err := ev.byRuleKind(env)
	if err != nil {
		return outcome{}, err
	}
	if note := ev.anchor(env, out.findings); note != "" {
		out.evidence = joinNonEmpty(out.evidence, note)
	}
	return out, nil
}

// eachArtifact runs the rule once per published artifact of its kind, in
// an environment with `artifact` bound (ADR 0008). skipped means the
// rule's own `when` held for none of them.
func (ev evaluation) eachArtifact() (outcome, bool, error) {
	var (
		outs    []outcome
		applied bool
	)
	for _, a := range ev.facts.ArtifactInstances(ev.rule.Artifact) {
		env := ev.env.WithArtifact(a)
		if ev.rule.When != "" {
			ok, err := env.Check(ev.rule.When, ev.rule.Params)
			if err != nil {
				return outcome{}, false, artifactErr(a, fmt.Errorf("when: %w", err))
			}
			if !ok {
				continue
			}
		}
		applied = true
		out, err := ev.once(env)
		if err != nil {
			return outcome{}, false, artifactErr(a, err)
		}
		for i := range out.findings {
			out.findings[i].Artifact = a.Name
		}
		if out.evidence != "" {
			out.evidence = named(a, out.evidence)
		}
		outs = append(outs, out)
	}
	return merge(outs), !applied, nil
}

// merge adds up the outcomes of several artifacts: every finding and every
// piece of evidence. The partial is the strongest among the failing
// artifacts', or none once one of them failed outright, so the result
// reports at the rule's severity.
func merge(outs []outcome) outcome {
	var (
		merged    outcome
		evidences []string
		outright  bool
	)
	for _, out := range outs {
		if out.evidence != "" {
			evidences = append(evidences, out.evidence)
		}
		if len(out.findings) == 0 {
			continue
		}
		merged.findings = append(merged.findings, out.findings...)
		switch {
		case out.partial == nil:
			outright = true
		case merged.partial == nil || out.partial.Severity > merged.partial.Severity:
			merged.partial = out.partial
		}
	}
	if outright {
		merged.partial = nil
	}
	merged.evidence = strings.Join(evidences, "; ")
	return merged
}

// anchor evaluates the rule's `locate` for its pathless findings and sets
// their Anchor. A locate that fails or leaves the repository anchors
// nothing; the returned note says why, for the result's evidence.
func (ev evaluation) anchor(env *celenv.Env, findings []model.Finding) string {
	if ev.rule.Locate == "" || !slices.ContainsFunc(findings, func(f model.Finding) bool { return f.Path == "" }) {
		return ""
	}
	loc, err := env.EvalString(ev.rule.Locate, ev.rule.Params)
	switch {
	case err != nil:
		return "locate: " + err.Error()
	case loc == "":
		return ""
	case !filepath.IsLocal(filepath.FromSlash(path.Join(ev.repo.Scope, loc))):
		return fmt.Sprintf("locate: %q is not a path inside the repository", loc)
	}
	for i := range findings {
		if findings[i].Path == "" {
			findings[i].Anchor = path.Clean(loc)
		}
	}
	return ""
}

// artifactErr names the artifact an error came from, when it has a name.
func artifactErr(a facts.Artifact, err error) error {
	if a.Name == "" {
		return err
	}
	return fmt.Errorf("%s: %w", a, err)
}

// named prefixes evidence with the artifact's name, when it has one.
func named(a facts.Artifact, text string) string {
	if a.Name == "" {
		return text
	}
	return a.Name + ": " + text
}

func joinNonEmpty(a, b string) string {
	if a == "" {
		return b
	}
	return a + "; " + b
}

// byRuleKind evaluates the rule by its kind in env.
func (ev evaluation) byRuleKind(env *celenv.Env) (outcome, error) {
	var (
		out outcome
		err error
	)
	switch ev.rule.Kind {
	case model.KindExpr:
		out.findings, err = evalExpr(env, ev.rule)
	case model.KindOutcome:
		out.findings, out.evidence, out.partial, err = evalOutcome(env, ev.rule, ev.caps.fallback(ev.rule))
	case model.KindGo:
		out.findings, out.evidence, err = evalGo(ev.ctx, ev.repo, ev.facts, ev.rule)
	case model.KindCommand:
		out.findings, err = evalCommand(ev.ctx, ev.repo, ev.facts, ev.rule)
	case model.KindCapability:
		err = fmt.Errorf("capability %s is checked by its implementations", ev.rule.ID)
	default:
		err = fmt.Errorf("unknown rule kind %q", ev.rule.Kind)
	}
	return out, err
}

// notApplicable decides whether a rule is out of scope. An error means the
// `when` expression could not be evaluated; the caller reports a rule error,
// because a rule that cannot run must never pass.
func notApplicable(env *celenv.Env, f facts.Facts, rule model.Rule, caps capabilities) (bool, string, error) {
	if !rule.AppliesToTier(f.Tier) {
		return true, fmt.Sprintf("tier %d not in %v", f.Tier, rule.Tiers), nil
	}
	if !rule.AppliesToStacks(f.Stacks) {
		return true, fmt.Sprintf("stacks %v not in %v", f.Stacks, rule.Stacks), nil
	}
	if !rule.AppliesToArtifacts(f.ArtifactKinds()) {
		return true, fmt.Sprintf("no %s is published (artifacts: %s)", rule.Artifact, orNone(f.ArtifactKinds())), nil
	}
	if why := implementationScope(f, rule, caps); why != "" {
		return true, why, nil
	}
	gates := []struct{ label, expr, why string }{{"gate", rule.Gate, "capability when: "}, {"when", rule.When, "when: "}}
	if perArtifact(f, rule) {
		gates = gates[:1] // the implementation's own `when` is asked per published artifact
	}
	for _, c := range gates {
		if c.expr == "" {
			continue
		}
		ok, err := env.Check(c.expr, rule.Params)
		if err != nil {
			return false, "", fmt.Errorf("%s: %w", c.label, err)
		}
		if !ok {
			return true, c.why + c.expr, nil
		}
	}
	return false, "", nil
}

func evalExpr(env *celenv.Env, rule model.Rule) ([]model.Finding, error) {
	msg := rule.Message
	if msg == "" {
		msg = rule.Title
	}
	if rule.Foreach == "" {
		ok, err := env.Check(rule.Expr, rule.Params)
		if err != nil || ok {
			return nil, err
		}
		return []model.Finding{{Message: msg, Evidence: "expr"}}, nil
	}
	return evalForeach(env, rule, msg)
}

// evalOutcome tries each satisfier (catalog ones first, then the repo's
// `accept` additions); the first that holds is the evidence of a pass.
// Otherwise the first matching partial, returned so its severity applies,
// or the rule's message is the finding.
func evalOutcome(env *celenv.Env, rule model.Rule, fallback *model.Rule) ([]model.Finding, string, *model.Partial, error) {
	type candidate struct {
		owner model.Rule
		s     model.Satisfier
	}
	var list []candidate
	for _, s := range append(append([]model.Satisfier{}, rule.Satisfiers...), rule.AcceptedSatisfiers()...) {
		list = append(list, candidate{rule, s})
	}
	// The capability's stack-neutral implementation counts for every stack.
	if fallback != nil {
		for _, s := range append(append([]model.Satisfier{}, fallback.Satisfiers...), fallback.AcceptedSatisfiers()...) {
			list = append(list, candidate{*fallback, s})
		}
	}
	for _, c := range list {
		ok, err := satisfied(env, c.owner, c.s)
		if err != nil {
			return nil, "", nil, fmt.Errorf("satisfier %s: %w", c.s.Name, err)
		}
		if ok {
			return nil, "satisfied by " + c.s.Name, nil, nil
		}
	}
	for i, p := range rule.Partials {
		ok, err := env.Check(p.Expr, rule.Params)
		if err != nil {
			return nil, "", nil, fmt.Errorf("partial %s: %w", p.Name, err)
		}
		if ok {
			return []model.Finding{{Message: p.Message, Evidence: p.Name}}, "", &rule.Partials[i], nil
		}
	}
	msg := rule.Message
	if msg == "" {
		msg = rule.Title
	}
	return []model.Finding{{Message: msg, Evidence: "unsatisfied"}}, "", nil, nil
}

func satisfied(env *celenv.Env, rule model.Rule, s model.Satisfier) (bool, error) {
	if s.When != "" {
		applies, err := env.Check(s.When, rule.Params)
		if err != nil || !applies {
			return false, err
		}
	}
	return env.Check(s.Expr, rule.Params)
}

// evalForeach evaluates Expr once per element of Foreach; each false element
// is a finding located at the element when it is a path-like string.
func evalForeach(env *celenv.Env, rule model.Rule, msg string) ([]model.Finding, error) {
	listPrg, err := env.CompileList(rule.Foreach)
	if err != nil {
		return nil, err
	}
	items, err := env.EvalList(listPrg, rule.Params)
	if err != nil {
		return nil, err
	}
	prg, err := env.Compile(rule.Expr)
	if err != nil {
		return nil, err
	}
	var findings []model.Finding
	for _, item := range items {
		ok, err := env.EvalBoolWith(prg, rule.Params, item)
		if err != nil {
			return nil, fmt.Errorf("item %v: %w", item, err)
		}
		if !ok {
			findings = append(findings, foreachFinding(env, msg, item))
		}
	}
	return findings, nil
}

// foreachFinding locates a finding from the failing item: a string is a
// path; a map uses its path/line keys and a short label from name, subject
// or hash, so a job or commit reads as itself instead of a dumped map.
func foreachFinding(env *celenv.Env, msg string, item any) model.Finding {
	f := model.Finding{Message: msg, Evidence: "foreach"}
	switch v := item.(type) {
	case string:
		if env.HasFile(v) {
			f.Path = v
		} else {
			f.Message = msg + " (" + v + ")"
		}
	case map[string]any:
		if p, ok := v["path"].(string); ok {
			f.Path = p
		}
		if n, ok := v["line"].(int64); ok {
			f.Line = int(n)
		}
		if label := itemLabel(v); label != "" {
			f.Message = msg + " (" + label + ")"
		}
	default:
		f.Message = fmt.Sprintf("%s (%v)", msg, item)
	}
	return f
}

func itemLabel(m map[string]any) string {
	for _, key := range []string{"name", "subject", "text"} {
		if s, ok := m[key].(string); ok && s != "" {
			return s
		}
	}
	if h, ok := m["hash"].(string); ok && len(h) >= 12 {
		return h[:12]
	}
	return ""
}

// executesCode reports whether a rule runs repository code: command
// rules, and Go rules that say so. They run only under --deep.
func executesCode(rule model.Rule) bool {
	if rule.Kind == model.KindCommand {
		return true
	}
	if rule.Kind == model.KindGo {
		c, ok := rules.Lookup(rule.ID)
		return ok && c.Deep()
	}
	return false
}

func evalGo(ctx context.Context, r *repo.Repo, f facts.Facts, rule model.Rule) ([]model.Finding, string, error) {
	checker, ok := rules.Lookup(rule.ID)
	if !ok {
		return nil, "", fmt.Errorf("no Go implementation registered for %s (binary too old for this catalog?)", rule.ID)
	}
	out, err := checker.Check(ctx, rules.Context{Repo: r, Facts: f, Params: rule.Params})
	if err != nil {
		return nil, "", err
	}
	return out.Findings, out.Evidence, nil
}

// applyExceptions marks findings covered by a non-expired exception and
// downgrades the result to excepted when all of them are. Path patterns are
// repository-relative, so a scope's findings are matched with the scope prefix.
func applyExceptions(res *model.Result, exceptions []model.Exception) {
	if res.Status != model.StatusFail {
		return
	}
	covered := 0
	for i := range res.Findings {
		candidate := res.Findings[i]
		if res.Scope != "" && candidate.Path != "" {
			candidate.Path = path.Join(res.Scope, candidate.Path)
		}
		for j := range exceptions {
			ex := &exceptions[j]
			if !res.Rule.Covers(ex.Rule) || ex.Expired || !matches(ex.Match, candidate) {
				continue
			}
			res.Findings[i].Exception = ex
			covered++
			break
		}
	}
	if covered == len(res.Findings) {
		res.Status = model.StatusExcepted
	}
}

// matches applies an exception's match pattern to a finding: empty matches
// everything; otherwise a glob against the path, or a regex (prefixed `re:`)
// against the message.
func matches(pattern string, f model.Finding) bool {
	if pattern == "" {
		return true
	}
	if re, ok := strings.CutPrefix(pattern, "re:"); ok {
		rx, err := regexp.Compile(re)
		return err == nil && rx.MatchString(f.Message)
	}
	if f.Path == "" {
		return false
	}
	return repo.MatchGlob(pattern, f.Path)
}

// implementationScope says why an implementation does not run here: the
// stack-neutral one when every stack has its own, a stack's exemption
// (`when: "false"`) with a reason a person can read. "" means it runs.
func implementationScope(f facts.Facts, rule model.Rule, caps capabilities) string {
	// Without a stack the stack-neutral implementation runs: every repository
	// is checked by something. Where that means nothing (no dependencies,
	// no code), the implementation's own `when` says so.
	switch {
	case rule.Stack == stacks.Any && len(f.Stacks) > 0 && len(caps.uncovered(rule.Capability, f.Stacks)) == 0:
		return "every stack here has its own implementation"
	case rule.Stack != "" && rule.When == "false":
		return "the capability does not apply to " + rule.Stack + " (see the requirement)"
	case rule.Artifact != "" && rule.When == "false":
		return "the capability does not apply to the artifact kind " + rule.Artifact + " (see the requirement)"
	}
	return ""
}

// capabilityGap is a capability's own result: shown where a present stack
// (or published artifact kind) has no implementation, so the gap in the
// catalog is visible, and for an artifact-keyed capability where nothing
// is published, so a release the detection missed is not a silent pass.
func capabilityGap(env *celenv.Env, rule model.Rule, f facts.Facts, caps capabilities) (model.Result, bool) {
	present := f.Stacks
	if rule.By == model.ByArtifact {
		present = f.ArtifactKinds()
	}
	gaps := caps.gaps(rule.ID, present)
	nothingPublished := rule.By == model.ByArtifact && len(present) == 0
	if (len(gaps) == 0 && !nothingPublished) || !rule.AppliesToTier(f.Tier) {
		return model.Result{}, false
	}
	if rule.When != "" {
		if ok, err := env.Check(rule.When, rule.Params); err != nil || !ok {
			return model.Result{}, false // where the capability does not apply, no gap either
		}
	}
	res := model.Result{Rule: rule, Severity: rule.Severity, Status: model.StatusNotApplicable}
	switch {
	case nothingPublished:
		res.Evidence = "no published artifact detected: nothing to check (pin facts.artifacts if the release publishes something detection misses)"
	case rule.By == model.ByArtifact:
		res.Evidence = fmt.Sprintf("no implementation for %s (add rules/%s/<artifact>.yaml)", strings.Join(gaps, ", "), rule.ID)
	default:
		res.Evidence = fmt.Sprintf("no implementation for %s (add rules/%s/<stack>.yaml)", strings.Join(gaps, ", "), rule.ID)
	}
	return res, true
}

// capabilities indexes the implementations among a scope's rules: which
// stacks (or artifact kinds) each capability covers, and its stack-neutral
// implementation.
type capabilities struct {
	targets map[string]map[string]bool
	neutral map[string]model.Rule
}

func capabilitiesOf(rules []model.Rule) capabilities {
	c := capabilities{targets: map[string]map[string]bool{}, neutral: map[string]model.Rule{}}
	for _, r := range rules {
		switch {
		case r.Capability == "":
		case r.Stack == stacks.Any:
			c.neutral[r.Capability] = r
		default:
			if c.targets[r.Capability] == nil {
				c.targets[r.Capability] = map[string]bool{}
			}
			c.targets[r.Capability][r.Target()] = true
		}
	}
	return c
}

// uncovered are the present stacks (or artifact kinds) without their own
// implementation.
func (c capabilities) uncovered(capability string, present []string) []string {
	var out []string
	for _, s := range present {
		if !c.targets[capability][s] {
			out = append(out, s)
		}
	}
	return out
}

// gaps are the present stacks or artifact kinds nothing checks the
// capability for.
func (c capabilities) gaps(capability string, present []string) []string {
	if _, ok := c.neutral[capability]; ok {
		return nil
	}
	return c.uncovered(capability, present)
}

func orNone(list []string) string {
	if len(list) == 0 {
		return "none"
	}
	return strings.Join(list, ", ")
}

// fallback returns the stack-neutral implementation whose satisfiers also
// count for a stack's own outcome implementation.
func (c capabilities) fallback(r model.Rule) *model.Rule {
	if r.Capability == "" || r.Stack == stacks.Any {
		return nil
	}
	if fb, ok := c.neutral[r.Capability]; ok && fb.Kind == model.KindOutcome {
		return &fb
	}
	return nil
}
