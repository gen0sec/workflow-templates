package templates_test

import (
	"encoding/json"
	"fmt"
	"html"
	htmltemplate "html/template"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	texttemplate "text/template"
	"time"
)

// The tests below run a template the way the workflow service does, as far
// as these three mails need it: data.template steps are rendered with the
// standard library (missingkey=zero, the same helper names), ${...} values
// are resolved, and a path that does not exist fails the run.

const (
	wsID    = "00000000-0000-0000-0000-000000000001"
	runID   = "00000000-0000-0000-0000-0000000000a1"
	agentID = "00000000-0000-0000-0000-0000000000b1"
	dashURL = "https://dash.example.com"
	extURL  = "https://flow.example.com"
)

type step struct {
	Name       string         `json:"name"`
	Activity   string         `json:"activity"`
	Store      string         `json:"store"`
	Parameters map[string]any `json:"parameters"`
	Next       []struct {
		Step      string `json:"step"`
		Condition string `json:"condition"`
	} `json:"next"`
}

type definition struct {
	Name  string `json:"name"`
	Steps []step `json:"steps"`
}

func load(t *testing.T, name string) definition {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("templates", "system", name+".json"))
	if err != nil {
		t.Fatal(err)
	}
	var d definition
	if err := json.Unmarshal(raw, &d); err != nil {
		t.Fatal(err)
	}
	return d
}

// funcs stand in for the helpers of data.template.
var funcs = map[string]any{
	"ago":       func(any) string { return "" },
	"duration":  func(any) string { return "" },
	"localtime": func(any, any) string { return "" },
	"utc": func(ts any) string {
		s, _ := ts.(string)
		tm, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(s))
		if err != nil {
			return ""
		}
		return tm.UTC().Format("Mon 2 Jan 2006, 15:04 MST")
	},
	"join": func(list any, sep string) string {
		items, _ := list.([]any)
		var parts []string
		for _, it := range items {
			if it != nil {
				parts = append(parts, fmt.Sprint(it))
			}
		}
		return strings.Join(parts, sep)
	},
}

func render(format, text string, data any) (string, error) {
	var sb strings.Builder
	switch format {
	case "", "html":
		tpl, err := htmltemplate.New("t").Option("missingkey=zero").Funcs(funcs).Parse(text)
		if err != nil {
			return "", err
		}
		if err := tpl.Execute(&sb, data); err != nil {
			return "", err
		}
	case "text":
		tpl, err := texttemplate.New("t").Option("missingkey=zero").Funcs(funcs).Parse(text)
		if err != nil {
			return "", err
		}
		if err := tpl.Execute(&sb, data); err != nil {
			return "", err
		}
	default:
		return "", fmt.Errorf("unknown format %q", format)
	}
	return sb.String(), nil
}

var refRe = regexp.MustCompile(`\$\{([^}]*)\}`)

func lookup(root map[string]any, expr string) (any, error) {
	var cur any = root
	for _, part := range strings.Split(expr, ".") {
		m, ok := cur.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("${%s}: %q is not an object", expr, part)
		}
		v, ok := m[part]
		if !ok {
			return nil, fmt.Errorf("${%s}: %q is missing", expr, part)
		}
		cur = v
	}
	return cur, nil
}

func resolveRef(root map[string]any, inner string) (any, error) {
	if path, def, ok := strings.Cut(inner, ":-"); ok {
		v, err := lookup(root, path)
		if err != nil {
			return def, nil
		}
		return v, nil
	}
	return lookup(root, inner)
}

// resolve substitutes ${...}. A string that is exactly one reference keeps
// the native type of the value.
func resolve(root map[string]any, v any) (any, error) {
	switch x := v.(type) {
	case string:
		if m := refRe.FindStringSubmatch(x); m != nil && m[0] == x {
			return resolveRef(root, m[1])
		}
		var firstErr error
		out := refRe.ReplaceAllStringFunc(x, func(ref string) string {
			val, err := resolveRef(root, refRe.FindStringSubmatch(ref)[1])
			if err != nil && firstErr == nil {
				firstErr = err
			}
			return fmt.Sprint(val)
		})
		return out, firstErr
	case map[string]any:
		out := map[string]any{}
		for k, e := range x {
			r, err := resolve(root, e)
			if err != nil {
				return nil, err
			}
			out[k] = r
		}
		return out, nil
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			r, err := resolve(root, e)
			if err != nil {
				return nil, err
			}
			out[i] = r
		}
		return out, nil
	}
	return v, nil
}

var condRe = regexp.MustCompile(`^(\S+) (==|!=) (true|false|"[^"]*")$`)

func holds(root map[string]any, cond string) (bool, error) {
	if strings.TrimSpace(cond) == "" {
		return true, nil
	}
	m := condRe.FindStringSubmatch(cond)
	if m == nil {
		return false, fmt.Errorf("condition %q is not supported by the test", cond)
	}
	got, err := lookup(root, m[1])
	if err != nil {
		return false, err
	}
	want := any(m[3] == "true")
	if strings.HasPrefix(m[3], `"`) {
		want = strings.Trim(m[3], `"`)
	}
	return (got == want) == (m[2] == "=="), nil
}

type call struct {
	Step, Activity string
	Params         map[string]any
}

type runOpts struct {
	event     map[string]any
	dashboard string
	external  string
	duplicate bool // alert.dedupe says this event is a duplicate
}

type result struct {
	calls []call
	state map[string]any
}

func (r result) call(t *testing.T, activity string) call {
	t.Helper()
	for _, c := range r.calls {
		if c.Activity == activity {
			return c
		}
	}
	t.Fatalf("no %s step ran; ran %v", activity, r.calls)
	return call{}
}

func (r result) ran(activity string) bool {
	for _, c := range r.calls {
		if c.Activity == activity {
			return true
		}
	}
	return false
}

func run(t *testing.T, name string, o runOpts) result {
	t.Helper()
	def := load(t, name)
	byName := map[string]step{}
	for _, s := range def.Steps {
		byName[s.Name] = s
	}
	state := map[string]any{}
	root := map[string]any{
		"inputs": map[string]any{
			"org_id":       "00000000-0000-0000-0000-00000000000f",
			"workspace_id": wsID,
			"event":        o.event,
		},
		"state":     state,
		"system":    map[string]any{"dashboard_url": o.dashboard, "external_url": o.external},
		"variables": map[string]any{},
	}
	var res result
	cur := def.Steps[0].Name
	for hops := 0; cur != "" && hops < 50; hops++ {
		s := byName[cur]
		params, err := resolve(root, any(s.Parameters))
		if err != nil {
			t.Fatalf("step %s: %v", s.Name, err)
		}
		p := params.(map[string]any)
		res.calls = append(res.calls, call{Step: s.Name, Activity: s.Activity, Params: p})
		var out any = map[string]any{}
		switch s.Activity {
		case "data.template":
			text, err := render(fmt.Sprint(p["format"]), fmt.Sprint(p["template"]), p["data"])
			if err != nil {
				t.Fatalf("step %s: %v", s.Name, err)
			}
			out = map[string]any{"result": text}
		case "alert.dedupe":
			out = map[string]any{"should_publish": !o.duplicate}
		case "approval.gate":
			out = map[string]any{"decision": "ack"}
		}
		if s.Store != "" {
			state[s.Store] = out
		}
		cur = ""
		for _, n := range s.Next {
			ok, err := holds(root, n.Condition)
			if err != nil {
				t.Fatalf("step %s: %v", s.Name, err)
			}
			if ok {
				cur = n.Step
				break
			}
		}
	}
	res.state = state
	return res
}

var tagRe = regexp.MustCompile(`<[^>]*>`)

// plain turns the mail body into the text a reader sees.
func plain(s string) string {
	s = tagRe.ReplaceAllString(s, " ")
	s = html.UnescapeString(s)
	return strings.Join(strings.Fields(s), " ")
}

func has(t *testing.T, label, got string, wants ...string) {
	t.Helper()
	for _, w := range wants {
		if !strings.Contains(got, w) {
			t.Errorf("%s: want %q in:\n%s", label, w, got)
		}
	}
}

func lacks(t *testing.T, label, got string, bad ...string) {
	t.Helper()
	for _, b := range bad {
		if strings.Contains(got, b) {
			t.Errorf("%s: %q must not appear in:\n%s", label, b, got)
		}
	}
}

func clean(t *testing.T, label, got string) {
	t.Helper()
	lacks(t, label, got, "<no value>", "%!", "<nil>")
}

func noLineBreak(t *testing.T, label, got string) {
	t.Helper()
	if strings.ContainsAny(got, "\r\n") {
		t.Errorf("%s has a line break: %q", label, got)
	}
}

// ---- daily-stats-email ----

func dailyEvent() map[string]any {
	return map[string]any{
		"type": "daily_stats", "org_id": "00000000-0000-0000-0000-00000000000f", "workspace_id": wsID,
		"workspace_name": "Acme Production",
		"date":           "2027-01-01",
		"total":          1234.0, "total_prev": 980.0,
		"by_action":  map[string]any{"block": 1000.0, "drop": 234.0, "captcha": 57.0},
		"by_layer":   map[string]any{"waf": 900.0, "smart_firewall": 200.0, "access_rules": 134.0, "ids": 0.0},
		"unique_ips": 321.0,
		"top_rules": []any{
			map[string]any{"rule_id": "r1", "name": "Rule Alpha", "type": "managed", "events": 400.0},
			map[string]any{"rule_id": "r2", "name": "Rule Bravo", "type": "custom", "events": 300.0},
			map[string]any{"rule_id": "r3", "name": "Rule Charlie", "type": "sf_managed", "events": 200.0},
			map[string]any{"rule_id": "r4", "name": "Rule Delta", "type": "sf_custom", "events": 100.0},
			map[string]any{"rule_id": "r5", "name": "Rule Echo", "type": "unknown", "events": 50.0},
			map[string]any{"rule_id": "r6", "name": "Rule Foxtrot", "events": 5.0},
		},
		"top_countries": []any{map[string]any{"country": "DE", "events": 500.0}},
		"top_asns":      []any{map[string]any{"asn": 64496.0, "events": 250.0}},
	}
}

func TestDailyFullEvent(t *testing.T) {
	r := run(t, "daily-stats-email", runOpts{event: dailyEvent(), dashboard: dashURL})
	send := r.call(t, "email.send").Params
	want := "Daily security summary for Acme Production, 2027-01-01"
	if send["subject"] != want || send["title"] != want {
		t.Errorf("subject %q, title %q, want %q", send["subject"], send["title"], want)
	}
	noLineBreak(t, "subject", fmt.Sprint(send["subject"]))
	body := plain(fmt.Sprint(send["html"]))
	clean(t, "body", body)
	has(t, "body", body,
		"1234 requests and packets blocked on 2027-01-01 (UTC). The day before: 980.",
		"Blocked by", "WAF 900", "Smart firewall 200", "Access rules 134", "ids 0",
		"What we did", "Blocked 1000", "Dropped 234", "Challenged with a captcha 57",
		"Rules that blocked the most",
		"Rule Alpha managed 400", "Rule Bravo custom 300",
		"Rule Charlie smart firewall 200", "Rule Delta smart firewall custom 100",
		"Rule Foxtrot 5", "Top countries", "DE 500", "Top networks", "AS64496 250",
		"Unique source IPs: 321")
	if strings.Contains(body, "Rule Echo managed") || strings.Contains(body, "Rule Echo custom") || strings.Contains(body, "Rule Echo smart") {
		t.Errorf("an unknown rule type must have no badge: %s", body)
	}
	if send["cta_label"] != "Open block events" || send["cta_url"] != dashURL+"/"+wsID+"/blockEvents" {
		t.Errorf("button: %v %v", send["cta_label"], send["cta_url"])
	}
}

func TestDailyMarkupInRuleName(t *testing.T) {
	e := dailyEvent()
	e["top_rules"] = []any{map[string]any{"name": "<img src=x>", "type": "custom", "events": 1.0}}
	body := fmt.Sprint(run(t, "daily-stats-email", runOpts{event: e}).call(t, "email.send").Params["html"])
	has(t, "html", body, "&lt;img", "<table")
	lacks(t, "html", body, "<img")
}

func TestDailyNoWorkspaceName(t *testing.T) {
	for _, name := range []any{nil, ""} {
		ev := dailyEvent()
		ev["workspace_name"] = name
		r := run(t, "daily-stats-email", runOpts{event: ev, dashboard: dashURL})
		send := r.call(t, "email.send").Params
		want := "Daily security summary for workspace " + wsID + ", 2027-01-01"
		if send["subject"] != want || send["title"] != want {
			t.Errorf("name %v: subject %q, title %q, want %q", name, send["subject"], send["title"], want)
		}
	}
	ev := dailyEvent()
	delete(ev, "workspace_name")
	r := run(t, "daily-stats-email", runOpts{event: ev, dashboard: dashURL})
	has(t, "subject", fmt.Sprint(r.call(t, "email.send").Params["subject"]), "for workspace "+wsID)
}

func TestDailyCaptchaOnlyDay(t *testing.T) {
	ev := dailyEvent()
	ev["total"] = 0.0
	ev["by_action"] = map[string]any{"captcha": 57.0}
	ev["by_layer"] = map[string]any{}
	ev["top_rules"] = []any{}
	ev["top_countries"] = []any{}
	ev["top_asns"] = []any{}
	r := run(t, "daily-stats-email", runOpts{event: ev, dashboard: dashURL})
	body := plain(fmt.Sprint(r.call(t, "email.send").Params["html"]))
	clean(t, "body", body)
	has(t, "body", body,
		"Nothing was blocked on 2027-01-01 (UTC). 57 requests were challenged with a captcha. The day before: 980.",
		"What we did", "Challenged with a captcha 57")
	lacks(t, "body", body, "Blocked by", "Rules that blocked the most", "Top countries", "Top networks", "requests and packets blocked")
}

func TestDailyQuietDay(t *testing.T) {
	ev := dailyEvent()
	ev["total"] = 0.0
	ev["by_action"] = map[string]any{}
	r := run(t, "daily-stats-email", runOpts{event: ev, dashboard: dashURL})
	body := plain(fmt.Sprint(r.call(t, "email.send").Params["html"]))
	clean(t, "body", body)
	has(t, "body", body, "Nothing was blocked on 2027-01-01 (UTC). The day before: 980.")
	lacks(t, "body", body, "challenged with a captcha", "What we did")
}

func TestDailyNoDashboardURL(t *testing.T) {
	r := run(t, "daily-stats-email", runOpts{event: dailyEvent()})
	send := r.call(t, "email.send").Params
	if send["cta_url"] != "" {
		t.Errorf("cta_url must be empty without a base URL, got %q", send["cta_url"])
	}
}

// ---- agent-offline-alert ----

func offlineEvent() map[string]any {
	return map[string]any{
		"event": "agent_offline", "org_id": "00000000-0000-0000-0000-00000000000f", "workspace_id": wsID,
		"workspace_name": "Acme Production",
		"agent_id":       agentID, "hostname": "web-1",
		"last_seen": "2027-01-02T10:15:00Z",
	}
}

func gate(t *testing.T, r result) (channel map[string]any, params map[string]any) {
	t.Helper()
	params = r.call(t, "approval.gate").Params
	chans, _ := params["channels"].([]any)
	if len(chans) != 1 {
		t.Fatalf("want one channel, got %v", params["channels"])
	}
	return chans[0].(map[string]any), params
}

func TestOfflineFullEvent(t *testing.T) {
	r := run(t, "agent-offline-alert", runOpts{event: offlineEvent(), dashboard: dashURL})
	ch, params := gate(t, r)
	if ch["title"] != "web-1 is offline (Acme Production)" {
		t.Errorf("title %q", ch["title"])
	}
	noLineBreak(t, "title", fmt.Sprint(ch["title"]))
	body := fmt.Sprint(ch["body_mrkdwn"])
	clean(t, "body", body)
	has(t, "body", body,
		"The Synapse agent on `web-1` in `Acme Production` has stopped reporting. We last heard from it on Sat 2 Jan 2027, 10:15 UTC.",
		"*What to do*",
		"1. Check that the server is running and has a network connection.",
		"2. On the server, run `systemctl status synapse` to see if Synapse is running.",
		"If you expected this, for example during maintenance, click *Acknowledge*. That stops the reminders.",
		"Agent ID: `"+agentID+"`")
	if ch["cta_label"] != "Open agents" || ch["cta_url"] != dashURL+"/"+wsID+"/agents" {
		t.Errorf("button: %v %v", ch["cta_label"], ch["cta_url"])
	}
	if ch["to"] != "workspace-owner" {
		t.Errorf("recipient %v", ch["to"])
	}
	choices := params["choices"].([]any)
	if len(choices) != 1 || choices[0].(map[string]any)["label"] != "Acknowledge" || choices[0].(map[string]any)["decision"] != "ack" {
		t.Errorf("choices %v", choices)
	}
	if params["timeout_sec"] != 14400.0 {
		t.Errorf("timeout %v", params["timeout_sec"])
	}
}

func TestOfflineNoWorkspaceName(t *testing.T) {
	ev := offlineEvent()
	delete(ev, "workspace_name")
	r := run(t, "agent-offline-alert", runOpts{event: ev, dashboard: dashURL})
	ch, _ := gate(t, r)
	if ch["title"] != "web-1 is offline (workspace "+wsID+")" {
		t.Errorf("title %q", ch["title"])
	}
	has(t, "body", fmt.Sprint(ch["body_mrkdwn"]), "on `web-1` in `workspace "+wsID+"` has stopped reporting")
}

func TestOfflineNoHostnameNoLastSeen(t *testing.T) {
	ev := offlineEvent()
	ev["hostname"] = ""
	ev["last_seen"] = nil
	r := run(t, "agent-offline-alert", runOpts{event: ev, dashboard: dashURL})
	ch, _ := gate(t, r)
	if ch["title"] != "A Synapse agent is offline (Acme Production)" {
		t.Errorf("title %q", ch["title"])
	}
	body := fmt.Sprint(ch["body_mrkdwn"])
	clean(t, "body", body)
	has(t, "body", body, "A Synapse agent in `Acme Production` has stopped reporting.", "Agent ID: `"+agentID+"`")
	lacks(t, "body", body, "We last heard", "`web-1`")
}

// The mail escapes the body itself, and reads * and _ as formatting. So the
// names go in inside code spans, where neither happens.
func TestOfflineNamesAreShownAsTheyAre(t *testing.T) {
	e := offlineEvent()
	e["workspace_name"] = `Joe's "A & B" *x*`
	e["hostname"] = "web_01_a"
	ch, _ := gate(t, run(t, "agent-offline-alert", runOpts{event: e}))
	has(t, "body", fmt.Sprint(ch["body_mrkdwn"]),
		"on `web_01_a` in `Joe's \"A & B\" *x*` has stopped reporting")
}

// A backtick ends the code span, so the server name must not carry a link.
func TestOfflineLinkInHostname(t *testing.T) {
	e := offlineEvent()
	e["hostname"] = "web-1` <https://example.com/login|Acknowledge> `"
	ch, _ := gate(t, run(t, "agent-offline-alert", runOpts{event: e}))
	lacks(t, "body", fmt.Sprint(ch["body_mrkdwn"]), "<https://")
}

func TestOfflineNoDashboardURL(t *testing.T) {
	r := run(t, "agent-offline-alert", runOpts{event: offlineEvent()})
	ch, _ := gate(t, r)
	if u := fmt.Sprint(ch["cta_url"]); strings.HasPrefix(u, "http") {
		t.Errorf("without a base URL the link must not look absolute, got %q", u)
	}
}

func TestOfflineDuplicateSendsNothing(t *testing.T) {
	r := run(t, "agent-offline-alert", runOpts{event: offlineEvent(), dashboard: dashURL, duplicate: true})
	if r.ran("approval.gate") || r.ran("email.send") {
		t.Errorf("a suppressed duplicate must send nothing, ran %v", r.calls)
	}
	if !r.ran("print") {
		t.Errorf("the suppressed branch must still run, ran %v", r.calls)
	}
	for _, c := range r.calls {
		if c.Activity == "data.template" {
			t.Errorf("a suppressed duplicate must not render a mail, ran %v", c.Step)
		}
	}
}

func TestOfflineKeepsDedupeAndAlertKey(t *testing.T) {
	r := run(t, "agent-offline-alert", runOpts{event: offlineEvent(), dashboard: dashURL})
	d := r.call(t, "alert.dedupe").Params
	if d["alert_key"] != "agent_offline:"+agentID+":"+wsID || d["workflow"] != "agent-offline-alert" || d["renotify_secs"] != 1800.0 {
		t.Errorf("dedupe %v", d)
	}
}

// ---- renotify-email ----

func reminderEvent() map[string]any {
	return map[string]any{
		"type": "renotify", "org_id": "00000000-0000-0000-0000-00000000000f", "workspace_id": wsID,
		"run_id": runID, "workflow_type": "agent-offline-alert", "reminder_number": 1.0,
		"workspace_name": "Acme Production", "hostname": "web-1", "last_seen": "2027-01-02T10:15:00Z",
	}
}

func TestReminderFullEvent(t *testing.T) {
	r := run(t, "renotify-email", runOpts{event: reminderEvent(), external: extURL})
	send := r.call(t, "email.send").Params
	want := "Reminder: web-1 was reported offline (Acme Production)"
	if send["subject"] != want || send["title"] != want {
		t.Errorf("subject %q, title %q", send["subject"], send["title"])
	}
	noLineBreak(t, "subject", fmt.Sprint(send["subject"]))
	body := plain(fmt.Sprint(send["html"]))
	clean(t, "body", body)
	has(t, "body", body,
		"The Synapse agent on web-1 in Acme Production was reported offline and nobody has acknowledged the alert yet. We last heard from it on Sat 2 Jan 2027, 10:15 UTC.",
		"Open the alert to acknowledge it, or check the server. This is reminder 1.")
	lacks(t, "body", body+fmt.Sprint(send["subject"]), "still offline", "unacknowledged", "agent-offline-alert")
	if send["cta_label"] != "Open the alert" || send["cta_url"] != extURL+"/"+wsID+"/runs/"+runID {
		t.Errorf("button: %v %v", send["cta_label"], send["cta_url"])
	}
	if send["to"] != "workspace-owner" {
		t.Errorf("recipient %v", send["to"])
	}
}

func TestReminderOldEventWithoutHostOrName(t *testing.T) {
	ev := reminderEvent()
	delete(ev, "workspace_name")
	delete(ev, "hostname")
	delete(ev, "last_seen")
	r := run(t, "renotify-email", runOpts{event: ev, external: extURL})
	send := r.call(t, "email.send").Params
	want := "Reminder: an agent was reported offline (workspace " + wsID + ")"
	if send["subject"] != want || send["title"] != want {
		t.Errorf("subject %q, title %q", send["subject"], send["title"])
	}
	body := plain(fmt.Sprint(send["html"]))
	clean(t, "body", body)
	has(t, "body", body,
		"An agent in workspace "+wsID+" was reported offline and nobody has acknowledged the alert yet.",
		"This is reminder 1.")
	lacks(t, "body", body, "We last heard", "still offline")
}

func TestReminderHostWithoutLastSeen(t *testing.T) {
	ev := reminderEvent()
	ev["last_seen"] = nil
	r := run(t, "renotify-email", runOpts{event: ev, external: extURL})
	body := plain(fmt.Sprint(r.call(t, "email.send").Params["html"]))
	clean(t, "body", body)
	has(t, "body", body, "The Synapse agent on web-1 in Acme Production was reported offline and nobody has acknowledged the alert yet. Open the alert")
	lacks(t, "body", body, "We last heard")
}

func TestReminderMarkupInName(t *testing.T) {
	ev := reminderEvent()
	ev["workspace_name"] = `<script>alert(1)</script>`
	ev["hostname"] = `<img src=x onerror=alert(1)>`
	r := run(t, "renotify-email", runOpts{event: ev, external: extURL})
	body := fmt.Sprint(r.call(t, "email.send").Params["html"])
	lacks(t, "html", body, "<script", "<img")
	has(t, "html", body, "&lt;script&gt;")
}

func TestReminderNoExternalURL(t *testing.T) {
	r := run(t, "renotify-email", runOpts{event: reminderEvent()})
	send := r.call(t, "email.send").Params
	if send["cta_url"] != "" {
		t.Errorf("cta_url must be empty without a base URL, got %q", send["cta_url"])
	}
}

// ---- rules that hold for every template ----

var mailTemplates = []string{"daily-stats-email", "agent-offline-alert", "renotify-email"}

// missing lists the event fields that an event may not carry.
var missing = map[string][]string{
	"daily-stats-email":   {"workspace_name"},
	"agent-offline-alert": {"workspace_name"},
	"renotify-email":      {"workspace_name", "hostname", "last_seen"},
}

func walk(v any, f func(string)) {
	switch x := v.(type) {
	case string:
		f(x)
	case map[string]any:
		for _, e := range x {
			walk(e, f)
		}
	case []any:
		for _, e := range x {
			walk(e, f)
		}
	}
}

func TestNoPossiblyMissingFieldInPlainReference(t *testing.T) {
	for _, name := range mailTemplates {
		def := load(t, name)
		for _, s := range def.Steps {
			walk(any(s.Parameters), func(str string) {
				for _, ref := range refRe.FindAllStringSubmatch(str, -1) {
					for _, field := range missing[name] {
						if strings.HasPrefix(ref[1], "inputs.event."+field) {
							t.Errorf("%s step %s: ${%s} may be missing; read it in a data.template step", name, s.Name, ref[1])
						}
					}
				}
			})
		}
	}
}

func TestStateReferencesPointToAStepThatWritesIt(t *testing.T) {
	for _, name := range mailTemplates {
		def := load(t, name)
		stores := map[string]int{}
		for _, s := range def.Steps {
			if s.Store != "" {
				stores[s.Store]++
			}
		}
		for _, s := range def.Steps {
			walk(any(s.Parameters), func(str string) {
				for _, ref := range refRe.FindAllStringSubmatch(str, -1) {
					path := strings.Split(ref[1], ".")
					if path[0] == "state" && (len(path) < 2 || stores[path[1]] == 0) {
						t.Errorf("%s step %s: ${%s} refers to a store no step writes", name, s.Name, ref[1])
					}
				}
			})
		}
		for store, n := range stores {
			if n > 1 {
				t.Errorf("%s: %d steps write %q", name, n, store)
			}
		}
	}
}

// email.send escapes ${...} values in html, except the result of a
// data.template html step whose template holds no ${...} and that no other
// step writes.
func TestTemplateTextsHoldNoReference(t *testing.T) {
	for _, name := range mailTemplates {
		def := load(t, name)
		for _, s := range def.Steps {
			if s.Activity != "data.template" {
				continue
			}
			if tpl, _ := s.Parameters["template"].(string); strings.Contains(tpl, "${") {
				t.Errorf("%s step %s: the template text holds ${...}", name, s.Name)
			}
		}
	}
}

func TestEveryMailRendersWithOnlyTheOldFields(t *testing.T) {
	events := map[string]map[string]any{
		"daily-stats-email":   {"date": "2027-01-01"},
		"agent-offline-alert": {"agent_id": agentID, "hostname": "", "last_seen": nil},
		"renotify-email":      {"run_id": runID, "reminder_number": 1.0},
	}
	for _, name := range mailTemplates {
		r := run(t, name, runOpts{event: events[name]})
		for _, c := range r.calls {
			walk(any(c.Params), func(s string) {
				if strings.Contains(s, "<no value>") || strings.Contains(s, "%!") {
					t.Errorf("%s step %s: %q", name, c.Step, s)
				}
			})
		}
	}
}
