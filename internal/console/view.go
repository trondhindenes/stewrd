package console

import (
	"encoding/json"
	"fmt"
	"html/template"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/pulumi/pulumi/sdk/v3/go/common/apitype"

	"stewrd/internal/store"
)

// secretSig marks an encrypted value inside state ({"4dabf…": "1b47…", "ciphertext": "…"}).
const secretSig = "4dabf18193072939515e22adb298388d"

var funcs = template.FuncMap{
	"ago":      ago,
	"abstime":  abstime,
	"duration": duration,
	"deref":    func(p *int) int { return *p },
	"lower":    strings.ToLower,
	"add":      func(a, b int) int { return a + b },
	"pad":      func(depth int) template.CSS { return template.CSS(fmt.Sprintf("padding-left: %drem", depth+1)) },
	"result":   resultClass,
	"kindverb": kindVerb,
	"list":     func(v ...string) []string { return v },
	"dict": func(kvs ...any) map[string]any {
		m := make(map[string]any, len(kvs)/2)
		for i := 0; i+1 < len(kvs); i += 2 {
			m[kvs[i].(string)] = kvs[i+1]
		}
		return m
	},
}

func ago(ts any) string {
	var t int64
	switch v := ts.(type) {
	case int64:
		t = v
	case *int64:
		if v == nil {
			return "never"
		}
		t = *v
	}
	if t == 0 {
		return "—"
	}
	d := time.Since(time.Unix(t, 0))
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return plural(int(d.Minutes()), "minute") + " ago"
	case d < 24*time.Hour:
		return plural(int(d.Hours()), "hour") + " ago"
	case d < 30*24*time.Hour:
		return plural(int(d.Hours()/24), "day") + " ago"
	}
	return time.Unix(t, 0).Format("2 Jan 2006")
}

func plural(n int, unit string) string {
	if n == 1 {
		return "1 " + unit
	}
	return fmt.Sprintf("%d %ss", n, unit)
}

func abstime(ts any) string {
	var t int64
	switch v := ts.(type) {
	case int64:
		t = v
	case *int64:
		if v == nil {
			return ""
		}
		t = *v
	}
	if t == 0 {
		return ""
	}
	return time.Unix(t, 0).Format("2006-01-02 15:04:05 MST")
}

func duration(start, end int64) string {
	if start == 0 || end == 0 || end < start {
		return "—"
	}
	d := time.Duration(end-start) * time.Second
	if d < time.Minute {
		return fmt.Sprintf("%ds", int(d.Seconds()))
	}
	return fmt.Sprintf("%dm %ds", int(d.Minutes()), int(d.Seconds())%60)
}

// resultClass maps an update status to a badge style.
func resultClass(status string) string {
	switch status {
	case "succeeded":
		return "ok"
	case "running":
		return "running"
	case "failed":
		return "bad"
	case "cancelled":
		return "warn"
	}
	return "muted"
}

func kindVerb(kind string) string {
	switch kind {
	case "update":
		return "Update"
	case "refresh":
		return "Refresh"
	case "destroy":
		return "Destroy"
	case "import":
		return "Import"
	case "preview":
		return "Preview"
	}
	return kind
}

// ---- updates ----

type changeCount struct {
	Op    string
	Sym   string
	Class string
	N     int
}

type updateRow struct {
	Version   int
	Kind      string
	Status    string
	Message   string
	StartTime int64
	EndTime   int64
	Changes   []changeCount
	Resources int
	Trigger   string
}

func updateRows(ups []*store.Update) []updateRow {
	out := make([]updateRow, 0, len(ups))
	for _, u := range ups {
		var prog apitype.UpdateProgramRequest
		_ = json.Unmarshal(u.Program, &prog)
		row := updateRow{Version: u.Version, Kind: u.Kind, Status: u.Status, Message: prog.Metadata.Message,
			StartTime: u.StartTime, EndTime: u.EndTime, Resources: u.ResourceCount}
		if row.StartTime == 0 {
			row.StartTime = u.Created
		}
		env := prog.Metadata.Environment
		switch {
		case env["git.headName"] != "":
			row.Trigger = strings.TrimPrefix(env["git.headName"], "refs/heads/")
			if h := env["git.head"]; len(h) >= 7 {
				row.Trigger += " @ " + h[:7]
			}
		}
		if len(u.ResourceChanges) > 0 {
			var m map[string]int
			_ = json.Unmarshal(u.ResourceChanges, &m)
			row.Changes = changeCounts(m)
		}
		out = append(out, row)
	}
	return out
}

var opOrder = []string{"create", "update", "replace", "create-replacement", "delete", "delete-replaced",
	"read", "refresh", "import", "same"}

func changeCounts(m map[string]int) []changeCount {
	var out []changeCount
	seen := map[string]bool{}
	add := func(op string) {
		if n := m[op]; n > 0 && !seen[op] {
			seen[op] = true
			l := opLabel(op)
			out = append(out, changeCount{Op: l.Past, Sym: l.Sym, Class: l.Class, N: n})
		}
	}
	for _, op := range opOrder {
		add(op)
	}
	rest := make([]string, 0)
	for op := range m {
		if !seen[op] {
			rest = append(rest, op)
		}
	}
	sort.Strings(rest)
	for _, op := range rest {
		add(op)
	}
	return out
}

type label struct{ Sym, Past, Class string }

func opLabel(op string) label {
	switch op {
	case "create":
		return label{"+", "created", "create"}
	case "update":
		return label{"~", "updated", "update"}
	case "delete":
		return label{"-", "deleted", "delete"}
	case "replace":
		return label{"+-", "replaced", "replace"}
	case "create-replacement":
		return label{"++", "created replacement", "replace"}
	case "delete-replaced", "discard-replaced":
		return label{"--", "deleted original", "replace"}
	case "same":
		return label{" ", "unchanged", "same"}
	case "read", "read-replacement":
		return label{">", "read", "read"}
	case "refresh":
		return label{"~", "refreshed", "update"}
	case "import", "import-replacement":
		return label{"=", "imported", "create"}
	case "remove-pending-replace":
		return label{"-", "cleaned up", "delete"}
	}
	return label{"·", op, "same"}
}

// ---- resources ----

type resourceOp struct {
	Op      string
	Failed  bool
	Version int
}

// opsFromEvents finds the last completed (or failed) step per URN in an update's engine events.
func opsFromEvents(events []json.RawMessage) map[string]resourceOp {
	ops := map[string]resourceOp{}
	for _, raw := range events {
		var e apitype.EngineEvent
		if json.Unmarshal(raw, &e) != nil {
			continue
		}
		switch {
		case e.ResOutputsEvent != nil && !e.ResOutputsEvent.Planning:
			m := e.ResOutputsEvent.Metadata
			// Deleting the replaced original is cleanup of the old instance; the resource in
			// state was "replaced".
			if m.Op == "delete-replaced" || m.Op == "discard-replaced" {
				continue
			}
			ops[m.URN] = resourceOp{Op: string(m.Op)}
		case e.ResOpFailedEvent != nil:
			m := e.ResOpFailedEvent.Metadata
			ops[m.URN] = resourceOp{Op: string(m.Op), Failed: true}
		}
	}
	return ops
}

type resourceRow struct {
	URN, Name, Type, ID string
	Depth               int
	Custom              bool
	Provider            bool
	Protect             bool
	Health              string // current condition: ok / pending / tainted / failed
	HealthClass         string
	Change              string // what the relevant update did to it
	ChangeClass         string
	ChangeVersion       int // update that made the change (0 = not shown)
	Package             string
}

func urnName(urn string) string {
	if i := strings.LastIndex(urn, "::"); i >= 0 {
		return urn[i+2:]
	}
	return urn
}

func resourceHealth(res apitype.ResourceV3, op resourceOp, pending map[string]string) (string, string) {
	urn := string(res.URN)
	switch {
	case pending[urn] != "":
		return pending[urn] + " interrupted", "warn"
	case op.Failed:
		return "failed", "bad"
	case len(res.InitErrors) > 0:
		return "init errors", "bad"
	case res.Delete:
		return "pending delete", "warn"
	case res.Taint:
		return "tainted", "warn"
	}
	return "ok", "ok"
}

func changeLabel(op resourceOp) (string, string) {
	switch {
	case op.Op == "":
		return "—", "same"
	case op.Failed:
		return presentVerb(op.Op) + " failed", "bad"
	}
	l := opLabel(op.Op)
	return l.Past, l.Class
}

// resourceRows orders resources as a parent/child tree (depth-first), like the CLI's output.
func resourceRows(dep *apitype.DeploymentV3, ops map[string]resourceOp) []resourceRow {
	pending := map[string]string{}
	for _, p := range dep.PendingOperations {
		pending[string(p.Resource.URN)] = string(p.Type)
	}
	children := map[string][]int{}
	present := map[string]bool{}
	for _, res := range dep.Resources {
		present[string(res.URN)] = true
	}
	var roots []int
	for i, res := range dep.Resources {
		if res.Parent != "" && present[string(res.Parent)] {
			children[string(res.Parent)] = append(children[string(res.Parent)], i)
		} else {
			roots = append(roots, i)
		}
	}
	var out []resourceRow
	visited := map[int]bool{}
	var walk func(i, depth int)
	walk = func(i, depth int) {
		if visited[i] {
			return
		}
		visited[i] = true
		res := dep.Resources[i]
		typ := string(res.Type)
		op := ops[string(res.URN)]
		health, hclass := resourceHealth(res, op, pending)
		change, cclass := changeLabel(op)
		pkg, _, _ := strings.Cut(typ, ":")
		out = append(out, resourceRow{
			URN: string(res.URN), Name: urnName(string(res.URN)), Type: typ, ID: string(res.ID),
			Depth: depth, Custom: res.Custom, Provider: strings.HasPrefix(typ, "pulumi:providers:"),
			Protect: res.Protect, Health: health, HealthClass: hclass, Change: change, ChangeClass: cclass,
			ChangeVersion: op.Version, Package: pkg,
		})
		for _, c := range children[string(res.URN)] {
			walk(c, depth+1)
		}
	}
	for _, i := range roots {
		walk(i, 0)
	}
	return out
}

type kv struct {
	Key    string
	Value  string
	Block  bool // multi-line (pretty-printed JSON)
	Secret bool
}

type resourceDetailView struct {
	resourceRow
	Parent       string
	ProviderRef  string
	Dependencies []string
	Inputs       []kv
	Outputs      []kv
	Created      string
	Modified     string
	External     bool
	InitErrors   []string
}

func resourceDetail(res apitype.ResourceV3, op resourceOp) resourceDetailView {
	rows := resourceRows(&apitype.DeploymentV3{Resources: []apitype.ResourceV3{res}}, map[string]resourceOp{
		string(res.URN): op,
	})
	d := resourceDetailView{
		resourceRow: rows[0], Parent: string(res.Parent), ProviderRef: res.Provider,
		Inputs: propRows(res.Inputs), Outputs: propRows(res.Outputs), External: res.External,
		InitErrors: res.InitErrors,
	}
	for _, dep := range res.Dependencies {
		d.Dependencies = append(d.Dependencies, string(dep))
	}
	if res.Created != nil {
		d.Created = res.Created.Format("2006-01-02 15:04:05 MST")
	}
	if res.Modified != nil {
		d.Modified = res.Modified.Format("2006-01-02 15:04:05 MST")
	}
	return d
}

// maskSecrets replaces encrypted values with a placeholder; the console never decrypts.
func maskSecrets(v any) (any, bool) {
	switch t := v.(type) {
	case map[string]any:
		if _, ok := t[secretSig]; ok {
			return "[secret]", true
		}
		out := make(map[string]any, len(t))
		found := false
		for k, x := range t {
			m, s := maskSecrets(x)
			out[k] = m
			found = found || s
		}
		return out, found
	case []any:
		out := make([]any, len(t))
		found := false
		for i, x := range t {
			m, s := maskSecrets(x)
			out[i] = m
			found = found || s
		}
		return out, found
	}
	return v, false
}

func propRows(m map[string]any) []kv {
	keys := make([]string, 0, len(m))
	for k := range m {
		if strings.HasPrefix(k, "__") { // internal bookkeeping such as __defaults
			continue
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]kv, 0, len(keys))
	for _, k := range keys {
		out = append(out, formatValue(k, m[k]))
	}
	return out
}

func formatValue(k string, v any) kv {
	masked, secret := maskSecrets(v)
	if s, ok := masked.(string); ok {
		return kv{Key: k, Value: s, Secret: secret && s == "[secret]"}
	}
	switch masked.(type) {
	case map[string]any, []any:
		b, _ := json.MarshalIndent(masked, "", "  ")
		return kv{Key: k, Value: string(b), Block: true, Secret: secret}
	}
	b, _ := json.Marshal(masked)
	return kv{Key: k, Value: string(b), Secret: secret}
}

func stackOutputs(dep *apitype.DeploymentV3) []kv {
	for _, res := range dep.Resources {
		if string(res.Type) == "pulumi:pulumi:Stack" && res.Parent == "" {
			return propRows(res.Outputs)
		}
	}
	return nil
}

func sortedTags(m map[string]string) []kv {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]kv, 0, len(keys))
	for _, k := range keys {
		out = append(out, kv{Key: k, Value: m[k]})
	}
	return out
}

func configRows(cfg map[string]apitype.ConfigValue) []kv {
	keys := make([]string, 0, len(cfg))
	for k := range cfg {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]kv, 0, len(keys))
	for _, k := range keys {
		v := cfg[k]
		if v.Secret {
			out = append(out, kv{Key: k, Value: "[secret]", Secret: true})
			continue
		}
		out = append(out, kv{Key: k, Value: v.String, Block: v.Object})
	}
	return out
}

// ---- update log ----

type logLine struct {
	Seq   int    `json:"seq"`
	TS    int    `json:"ts"` // unix seconds
	Text  string `json:"text"`
	Class string `json:"cls"`
	Sym   string `json:"sym"`
	Time  string `json:"-"` // "+Ns" relative to the update's start (static pages)
}

var colorTags = regexp.MustCompile(`<\{%[^%]*%\}>|\x1b\[[0-9;]*m`)

func stripColors(s string) string { return colorTags.ReplaceAllString(s, "") }

// logLines turns engine events into a readable, CLI-like log. start is the update's start time
// (unix seconds); 0 means "first event".
func logLines(events []json.RawMessage, preview bool, start int64) []logLine {
	var out []logLine
	for _, raw := range events {
		var e apitype.EngineEvent
		if json.Unmarshal(raw, &e) != nil {
			continue
		}
		if start == 0 {
			start = int64(e.Timestamp)
		}
		if l, ok := eventLine(e, preview); ok {
			if e.Timestamp > 0 && start > 0 {
				l.Time = fmt.Sprintf("+%ds", max(int64(e.Timestamp)-start, 0))
			}
			out = append(out, l)
		}
	}
	return out
}

// eventLine renders one engine event as a timeline line, if it deserves one.
func eventLine(e apitype.EngineEvent, preview bool) (logLine, bool) {
	l := logLine{Seq: e.Sequence, TS: e.Timestamp}
	switch {
	case e.ResourcePreEvent != nil && !e.ResourcePreEvent.Planning:
		m := e.ResourcePreEvent.Metadata
		if m.Op == "same" || preview {
			return l, false
		}
		lb := opLabel(string(m.Op))
		l.Sym, l.Class = lb.Sym, lb.Class+" dim"
		l.Text = fmt.Sprintf("%s %s %s…", m.Type, urnName(m.URN), presentParticiple(string(m.Op)))
	// In a preview every step event is a planning event; in a real update we only want the
	// completed (non-planning) ones.
	case e.ResOutputsEvent != nil && (preview || !e.ResOutputsEvent.Planning):
		m := e.ResOutputsEvent.Metadata
		if m.Op == "same" {
			return l, false
		}
		lb := opLabel(string(m.Op))
		verb := lb.Past
		if preview {
			verb = "would be " + lb.Past
		}
		l.Sym, l.Class = lb.Sym, lb.Class
		l.Text = fmt.Sprintf("%s %s %s%s", m.Type, urnName(m.URN), verb, diffSuffix(m.Diffs))
	case e.ResOpFailedEvent != nil:
		m := e.ResOpFailedEvent.Metadata
		l.Sym, l.Class = "✗", "bad"
		l.Text = fmt.Sprintf("%s %s %s failed", m.Type, urnName(m.URN), m.Op)
	case e.DiagnosticEvent != nil && !e.DiagnosticEvent.Ephemeral:
		d := e.DiagnosticEvent
		msg := strings.TrimRight(stripColors(d.Message), "\n")
		if msg == "" {
			return l, false
		}
		l.Class = "diag"
		switch d.Severity {
		case "error":
			l.Class = "bad"
		case "warning":
			l.Class = "warn"
		}
		prefix := ""
		if d.URN != "" {
			prefix = urnName(d.URN) + ": "
		}
		l.Sym, l.Text = severitySym(d.Severity), prefix+msg
	case e.StdoutEvent != nil:
		msg := strings.TrimRight(stripColors(e.StdoutEvent.Message), "\n")
		if strings.TrimSpace(msg) == "" {
			return l, false
		}
		l.Class, l.Text = "dim", msg
	case e.SummaryEvent != nil:
		s := e.SummaryEvent
		parts := []string{}
		for _, c := range changeCounts(opMap(s.ResourceChanges)) {
			parts = append(parts, fmt.Sprintf("%d %s", c.N, c.Op))
		}
		l.Sym, l.Class = "∑", "summary"
		l.Text = fmt.Sprintf("Resources: %s · duration %ds", strings.Join(parts, ", "), s.DurationSeconds)
	default:
		return l, false
	}
	return l, true
}

func diffSuffix(diffs []string) string {
	if len(diffs) == 0 {
		return ""
	}
	return " [diff: ~" + strings.Join(diffs, ", ~") + "]"
}

func presentParticiple(op string) string {
	switch op {
	case "create-replacement":
		return "creating replacement"
	case "delete-replaced", "discard-replaced":
		return "deleting original"
	}
	v := presentVerb(op)
	return strings.TrimSuffix(v, "e") + "ing"
}

// stepUpdate is one resource's progress, streamed to the live progress table.
type stepUpdate struct {
	Seq    int    `json:"seq"`
	TS     int    `json:"ts"`
	URN    string `json:"urn"`
	Parent string `json:"parent"`
	Type   string `json:"type"`
	Name   string `json:"name"`
	Phase  string `json:"phase"` // "pending", "done" or "failed"
	Label  string `json:"label"` // e.g. "creating", "created", "create failed", "would be created"
	Sym    string `json:"sym"`
	Class  string `json:"cls"`
	Diffs  string `json:"diffs,omitempty"`
	// Cleanup marks deleting the replaced original: the resource's outcome stays "replaced".
	Cleanup bool `json:"cleanup,omitempty"`
}

// eventStep extracts a resource progress change from an engine event, if it has one.
func eventStep(e apitype.EngineEvent, preview bool) (stepUpdate, bool) {
	var m apitype.StepEventMetadata
	phase := ""
	switch {
	case e.ResourcePreEvent != nil && (preview || !e.ResourcePreEvent.Planning):
		m, phase = e.ResourcePreEvent.Metadata, "pending"
	case e.ResOutputsEvent != nil && (preview || !e.ResOutputsEvent.Planning):
		m, phase = e.ResOutputsEvent.Metadata, "done"
	case e.ResOpFailedEvent != nil:
		m, phase = e.ResOpFailedEvent.Metadata, "failed"
	default:
		return stepUpdate{}, false
	}
	s := stepUpdate{Seq: e.Sequence, TS: e.Timestamp, URN: m.URN, Type: m.Type, Name: urnName(m.URN), Phase: phase}
	if m.New != nil {
		s.Parent = m.New.Parent
	} else if m.Old != nil {
		s.Parent = m.Old.Parent
	}
	op := string(m.Op)
	s.Cleanup = op == "delete-replaced" || op == "discard-replaced"
	lb := opLabel(op)
	s.Sym, s.Class = lb.Sym, lb.Class
	switch {
	case phase == "failed":
		s.Label, s.Class, s.Sym = presentVerb(op)+" failed", "bad", "✗"
	case op == "same":
		s.Label = "unchanged"
		if phase == "pending" {
			s.Label = ""
		}
	case preview:
		s.Label = "would be " + lb.Past
		if phase == "pending" {
			s.Label = "planning " + presentVerb(op)
		}
	case phase == "pending":
		s.Label = presentParticiple(op)
	default:
		s.Label = lb.Past
	}
	if phase != "pending" {
		s.Diffs = diffSuffix(m.Diffs)
	}
	return s, true
}

func presentVerb(op string) string {
	switch op {
	case "create", "create-replacement":
		return "create"
	case "update", "refresh":
		return "update"
	case "delete", "delete-replaced", "discard-replaced":
		return "delete"
	case "replace":
		return "replace"
	case "read", "read-replacement":
		return "read"
	case "import", "import-replacement":
		return "import"
	}
	return op
}

func severitySym(sev string) string {
	switch sev {
	case "error":
		return "✗"
	case "warning":
		return "!"
	}
	return "i"
}

func opMap(m map[apitype.OpType]int) map[string]int {
	out := make(map[string]int, len(m))
	for k, v := range m {
		out[string(k)] = v
	}
	return out
}
