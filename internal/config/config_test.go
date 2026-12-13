package config

import (
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ziliding/hermes-roomd/internal/roster"
)

const good = `
homeserver: http://127.0.0.1:8008
user: "@alex:example.com"
rooms: ["!abc:example.com"]
bots:
  ada:
    display: Ada
    mxid: "@ada:example.com"
    access_token_env: T_ADA
    hermes: { base_url: "http://127.0.0.1:8642/p/ada-group", key_env: K_ADA }
  cleo:
    display: Cleo
    mxid: "@cleo:example.com"
    access_token_env: T_CLEO
    hermes: { base_url: "http://127.0.0.1:8642/p/cleo-group", key_env: K_CLEO }
`

func env(m map[string]string) func(string) (string, bool) {
	return func(k string) (string, bool) { v, ok := m[k]; return v, ok }
}

var allEnv = map[string]string{"T_ADA": "tn", "K_ADA": "kn", "T_CLEO": "tu", "K_CLEO": "ku"}

func TestParseDefaultsAndSecrets(t *testing.T) {
	c, err := Parse([]byte(good), env(allEnv))
	if err != nil {
		t.Fatal(err)
	}
	if c.MsgType != MsgText || c.UserDisplay != "Alex" || c.HermesTimeout != DefaultHermesTimeout {
		t.Fatalf("defaults not applied: %+v", c)
	}
	if a := c.Agents["cleo"]; a.Seat.AccessToken != "tu" || a.Hermes.Key != "ku" || a.Name != "cleo" {
		t.Fatalf("secrets not resolved: %+v", a)
	}
}

func TestEncryption(t *testing.T) {
	c, err := Parse([]byte(good), env(allEnv))
	if err != nil {
		t.Fatal(err)
	}
	if c.Encryption.Enabled || c.Encryption.StoreDir != DefaultCryptoStoreDir {
		t.Fatalf("absent block: %+v", c.Encryption)
	}
	on := good + "encryption: { enabled: true, pickle_key_env: P }\n"
	if _, err := Parse([]byte(on), env(allEnv)); err == nil || !strings.Contains(err.Error(), "encryption.pickle_key_env: environment variable P is not set") {
		t.Fatalf("unset pickle key: %v", err)
	}
	withKey := map[string]string{"P": " secret "}
	for k, v := range allEnv {
		withKey[k] = v
	}
	c, err = Parse([]byte(on), env(withKey))
	if err != nil {
		t.Fatal(err)
	}
	if c.Encryption.PickleKey != "secret" || c.Encryption.StoreOf("ada") != filepath.Join("crypto", "ada.db") {
		t.Fatalf("enabled block: %+v", c.Encryption)
	}

	withRecovery := strings.Replace(on, "access_token_env: T_ADA", "access_token_env: T_ADA\n    recovery_key_env: R_ADA", 1)
	withKey["R_ADA"] = "EsTx key"
	c, err = Parse([]byte(withRecovery), env(withKey))
	if err != nil || c.Agents["ada"].Seat.RecoveryKey != "EsTx key" || c.Agents["cleo"].Seat.RecoveryKey != "" {
		t.Fatalf("recovery key: %v %+v", err, c.Agents["ada"])
	}
	off := strings.Replace(good, "access_token_env: T_ADA", "access_token_env: T_ADA\n    recovery_key_env: R_ADA", 1)
	if _, err := Parse([]byte(off), env(withKey)); err == nil || !strings.Contains(err.Error(), "recovery_key_env needs encryption.enabled") {
		t.Fatalf("recovery key without encryption: %v", err)
	}
}

func TestParseRoomIDShapes(t *testing.T) {
	for _, id := range []string{"!abc:example.com", "!K2xh2cckIpNY0GU1mLjjGKFzK9MS1veWcGbeKysPcoU"} {
		y := strings.Replace(good, "!abc:example.com", id, 1)
		if _, err := Parse([]byte(y), env(allEnv)); err != nil {
			t.Errorf("room %q rejected: %v", id, err)
		}
	}
}

func TestParseRejects(t *testing.T) {
	tests := []struct {
		name, yaml string
		env        map[string]string
		wantErr    string
	}{
		{"missing secret", good, map[string]string{"T_ADA": "x", "K_ADA": "x", "T_CLEO": "x"}, "K_CLEO is not set"},
		{"unknown field", good + "bogus: 1\n", allEnv, "bogus"},
		{"bad msgtype", good + "msgtype: m.emote\n", allEnv, "msgtype"},
		{"room setting at the top level", good + "max_bot_turns: 3\nlistener: ada\n", allEnv, "listener (now rooms[].notifier), max_bot_turns (now rooms[].max_bot_turns)"},
		{"alias instead of room id", strings.Replace(good, "!abc:example.com", "#group:example.com", 1), allEnv, "not a room id"},
		{"display collides with user", good + "user_display: Ada\n", allEnv, "collides"},
		{"display collides case-insensitive", strings.Replace(good, "display: Cleo", "display: ADA", 1), allEnv, "collides"},
		{"bad bot key", strings.Replace(good, "  cleo:\n", "  Cleo-Bot:\n", 1), allEnv, "agent name \"Cleo-Bot\" must match"},
		{"router enabled without key env", good + routerOn, allEnv, "ROOMD_ROUTER_KEY is not set"},
		{"router enabled without model", good + strings.Replace(routerOn, "  model: flash\n", "", 1), withRouterKey, "router.model"},
		{"router enabled with bad url", good + strings.Replace(routerOn, "https://api.example.com/v1", "api.example.com", 1), withRouterKey, "router.base_url"},
		{"router unknown field", good + routerOn + "  bogus: 1\n", withRouterKey, "bogus"},
		{"relative media dir", good + "media_dirs: [output]\n", allEnv, "media_dirs: \"output\" must be an absolute path"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Parse([]byte(tt.yaml), env(tt.env))
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("err = %v, want containing %q", err, tt.wantErr)
			}
		})
	}
}

const routerOn = `router:
  enabled: true
  base_url: https://api.example.com/v1
  model: flash
  key_env: ROOMD_ROUTER_KEY
`

var withRouterKey = func() map[string]string {
	m := map[string]string{"ROOMD_ROUTER_KEY": "rk"}
	for k, v := range allEnv {
		m[k] = v
	}
	return m
}()

func TestRouterConfig(t *testing.T) {
	// Absent block: router off, no key needed (phase-1 configs keep working).
	c, err := Parse([]byte(good), env(allEnv))
	if err != nil {
		t.Fatal(err)
	}
	if c.Router.Enabled {
		t.Fatal("router enabled by default")
	}
	// Disabled block: nothing validated, key env not required.
	if _, err := Parse([]byte(good+"router:\n  enabled: false\n  key_env: ROOMD_ROUTER_KEY\n"), env(allEnv)); err != nil {
		t.Fatalf("disabled router block rejected: %v", err)
	}
	c, err = Parse([]byte(good+routerOn), env(withRouterKey))
	if err != nil {
		t.Fatal(err)
	}
	r := c.Router
	if !r.Enabled || r.Key != "rk" || r.Timeout != DefaultRouterTimeout || r.Window != DefaultRouterWindow || r.JSONMode == nil || !*r.JSONMode {
		t.Fatalf("router defaults/secrets: %+v", r)
	}
	c, err = Parse([]byte(good+routerOn+"  json_mode: false\n  window: 5\n  timeout: 3s\n"), env(withRouterKey))
	if err != nil {
		t.Fatal(err)
	}
	if *c.Router.JSONMode || c.Router.Window != 5 || c.Router.Timeout != 3*time.Second {
		t.Fatalf("router overrides: %+v", c.Router)
	}
}

// loadExample loads the example config at path as it is, given every env
// var it names and the files it points at: the shipped rules and worker
// files, and stand-ins for the git-ignored persona and per-room rules files.
func loadExample(t *testing.T, path string) (*Config, string) {
	t.Helper()
	dir := t.TempDir()
	example, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	files := map[string][]byte{"roomd.yaml": example}
	for _, f := range []string{"rules/rules.md", "rules/dm.md", "rules/worker.md", "rules/worker-prompt.md", "rules/task.md"} {
		if files[f], err = os.ReadFile("../../deploy/" + f); err != nil {
			t.Fatal(err)
		}
	}
	for _, m := range regexp.MustCompile(`(?m)^\s*(?:prompt_file|persona_file|rules_file|instructions_file):\s*(\S+)`).FindAllSubmatch(example, -1) {
		if f := string(m[1]); files[f] == nil {
			files[f] = []byte("Stand-in for " + f + ", {{name}}.")
		}
	}
	for name, body := range files {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), body, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, m := range regexp.MustCompile(`(?m)^\s*\w+_env:\s*(\w+)`).FindAllSubmatch(example, -1) {
		t.Setenv(string(m[1]), "x")
	}
	c, err := Load(filepath.Join(dir, "roomd.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	return c, dir
}

func TestShippedExampleConfigLoads(t *testing.T) {
	c, dir := loadExample(t, "../../deploy/roomd.example.yaml")
	if len(c.SeatedNames()) == 0 || len(c.LegacyKeys) > 0 || c.HermesTimeout != 5*time.Minute || len(c.Rooms) == 0 || !strings.Contains(c.Rooms[0].Rules, "{{name}}") {
		t.Fatalf("unexpected example config: seated=%v legacy=%v timeout=%v rooms=%d", c.SeatedNames(), c.LegacyKeys, c.HermesTimeout, len(c.Rooms))
	}
	if c.StateDB != filepath.Join(dir, "roomd.db") {
		t.Fatalf("state_db not resolved relative to config: %s", c.StateDB)
	}
}

// The commented headless native general in the example loads in place of
// the Hermes one.
func TestExampleHeadlessNativeGeneralLoads(t *testing.T) {
	raw, err := os.ReadFile("../../deploy/roomd.example.yaml")
	if err != nil {
		t.Fatal(err)
	}
	s := string(raw)
	start := strings.Index(s, "\n  general:\n")
	commented := strings.Index(s, "  # general:\n")
	end := strings.Index(s, "  # A seated native agent can run tasks too")
	if start < 0 || commented < start || end < commented {
		t.Fatal("the example no longer has a Hermes general followed by a commented native one")
	}
	var native []string
	for _, line := range strings.Split(s[commented:end], "\n") {
		if strings.HasPrefix(line, "  # ") && !strings.HasPrefix(line, "  # The same worker") {
			line = "  " + strings.TrimPrefix(line, "  # ")
		}
		native = append(native, line)
	}
	// Keep the Hermes general's leading comment out of the way: cut from its
	// key to the commented block.
	edited := s[:start+1] + strings.Join(native, "\n") + s[end:]
	// Its search tool needs the commented search block too, and that block's
	// commented chatgpt provider.
	uncomment := func(s, start, prefix string) string {
		i := strings.Index(s, start)
		if i < 0 {
			t.Fatalf("the example no longer has %q", start)
		}
		j := i + 1 + strings.Index(s[i+1:], "\n\n")
		return s[:i] + strings.ReplaceAll(s[i:j], "\n"+prefix+"# ", "\n"+prefix) + s[j:]
	}
	edited = uncomment(edited, "\n# search:\n", "")
	edited = uncomment(edited, "\n  # chatgpt:", "  ")
	path := filepath.Join(t.TempDir(), "roomd.example.yaml")
	if err := os.WriteFile(path, []byte(edited), 0o600); err != nil {
		t.Fatal(err)
	}
	c, _ := loadExample(t, path)
	g := c.Agents["general"]
	if g == nil || g.Backend != BackendNative || g.Seated() || len(g.WorkspaceTools()) != 6 || g.Exec[0] != "sudo" || g.Workdir != "/home/roomd-worker" ||
		!strings.Contains(g.Native.Prompt, "headless helper") {
		t.Fatalf("general %+v", g)
	}
	if c.Search.API != SearchChatGPT || c.Search.P == nil || c.Search.P.Auth != AuthChatGPT {
		t.Fatalf("search %+v", c.Search)
	}
}

// The commented seated cleo in the example loads as a delegation target of
// eve once uncommented and named in eve's delegates_to.
func TestExampleSeatedTargetLoads(t *testing.T) {
	raw, err := os.ReadFile("../../deploy/roomd.example.yaml")
	if err != nil {
		t.Fatal(err)
	}
	s := string(raw)
	start, end := strings.Index(s, "  # cleo:\n"), strings.Index(s, "\ndelegation:")
	const eveTargets = "    delegates_to: [general]  "
	if start < 0 || end < start || !strings.Contains(s, eveTargets) {
		t.Fatal("the example no longer has a commented cleo before delegation, or eve's delegates_to changed")
	}
	block := regexp.MustCompile(`(?m)^  # `).ReplaceAllString(s[start:end], "  ")
	s = strings.Replace(s[:start]+block+s[end:], eveTargets, "    delegates_to: [general, cleo]", 1)
	path := filepath.Join(t.TempDir(), "roomd.example.yaml")
	if err := os.WriteFile(path, []byte(s), 0o600); err != nil {
		t.Fatal(err)
	}
	c, _ := loadExample(t, path)
	cleo := c.Agents["cleo"]
	if cleo == nil || !cleo.Seated() || cleo.Backend != BackendNative || cleo.Timeout != DefaultAgentTimeout ||
		!strings.Contains(cleo.Instructions, "NEEDS_INPUT") || !slices.Contains(c.TaskAgentNames(), "cleo") {
		t.Fatalf("cleo %+v", cleo)
	}
}

// The example in the old shape (bots, workers, tasks) and the shipped one
// in the agents shape load to the same agents, rooms and delegation.
func TestOldAndNewExampleLoadTheSame(t *testing.T) {
	type view struct {
		Agent
		Provider Provider
	}
	views := func(c *Config, dir string) map[string]view {
		out := map[string]view{}
		for name, a := range c.Agents {
			v := view{Agent: *a}
			v.Seat = nil
			if a.Seat != nil {
				s := *a.Seat
				v.Seat = &s
			}
			if a.Native != nil {
				n := *a.Native
				v.Provider = Provider{API: n.P.API, BaseURL: n.P.BaseURL, Key: n.P.Key} // names and env var names may differ
				n.Provider, n.P = "", nil
				n.PromptFile = strings.TrimPrefix(n.PromptFile, dir)
				v.Native = &n
			}
			v.InstructionsFile = strings.TrimPrefix(a.InstructionsFile, dir)
			if a.Hermes != nil {
				h := *a.Hermes
				v.Hermes = &h
			}
			out[name] = v
		}
		return out
	}
	oldC, oldDir := loadExample(t, "testdata/old-shape.yaml")
	newC, newDir := loadExample(t, "../../deploy/roomd.example.yaml")
	if len(oldC.LegacyKeys) == 0 || len(newC.LegacyKeys) != 0 {
		t.Fatalf("legacy keys: old %q, new %q", oldC.LegacyKeys, newC.LegacyKeys)
	}
	if o, n := views(oldC, oldDir), views(newC, newDir); !reflect.DeepEqual(o, n) {
		t.Fatalf("agents differ:\nold %+v\nnew %+v", o, n)
	}
	if oldC.Delegation != newC.Delegation {
		t.Fatalf("delegation: old %+v, new %+v", oldC.Delegation, newC.Delegation)
	}
	for i := range oldC.Rooms {
		if o, n := oldC.Rooms[i], newC.Rooms[i]; !slices.Equal(o.Bots, n.Bots) || o.Notifier != n.Notifier {
			t.Fatalf("room %d: old %v/%s, new %v/%s", i, o.Bots, o.Notifier, n.Bots, n.Notifier)
		}
	}
}

func TestMissingBlurbs(t *testing.T) {
	y := strings.Replace(good, "    hermes: { base_url: \"http://127.0.0.1:8642/p/cleo-group\", key_env: K_CLEO }\n",
		"    hermes: { base_url: \"http://127.0.0.1:8642/p/cleo-group\", key_env: K_CLEO }\n    blurb: a cheerful singer\n", 1)
	c, err := Parse([]byte(y), env(allEnv))
	if err != nil {
		t.Fatal(err)
	}
	if got := c.MissingBlurbs(); len(got) != 1 || got[0] != "ada" {
		t.Fatalf("MissingBlurbs = %v, want [ada]", got)
	}
	c.Agents["ada"].Blurb = " " + PlaceholderBlurb
	if got := c.MissingBlurbs(); len(got) != 1 || got[0] != "ada" {
		t.Fatalf("placeholder not detected: %v", got)
	}
}

const memoryOn = `
memory:
  enabled: true
  api_url: http://localhost:8888
`

const routerModelOnly = `
router:
  enabled: false
  base_url: https://api.example.com/v1
  model: cheap
  key_env: ROOMD_ROUTER_KEY
`

func TestMemoryConfigDefaults(t *testing.T) {
	// Absent block: memory off, nothing required (phase-2 configs keep working).
	c, err := Parse([]byte(good), env(allEnv))
	if err != nil {
		t.Fatal(err)
	}
	if c.Memory.Enabled || c.Memory.RecallOn() || c.Memory.RetainOn() {
		t.Fatalf("memory on by default: %+v", c.Memory)
	}
	// Disabled block with junk: not validated.
	if _, err := Parse([]byte(good+"memory:\n  enabled: false\n  api_url: nope\n  retain: {mode: bogus}\n"), env(allEnv)); err != nil {
		t.Fatalf("disabled memory block rejected: %v", err)
	}

	c, err = Parse([]byte(good+routerModelOnly+memoryOn), env(withRouterKey))
	if err != nil {
		t.Fatal(err)
	}
	m := c.Memory
	if !m.RecallOn() || !m.RetainOn() || m.BankID != "roomd-group" || m.APIKey != "" ||
		m.Recall.MaxTokens != DefaultRecallMaxTokens || m.Recall.Budget != "low" || m.Recall.Timeout != DefaultRecallTimeout ||
		*m.Recall.MinScore != DefaultRecallMinScore || m.Retain.Mode != RetainSummary || m.Retain.IdleMinutes != DefaultRetainIdleMinutes ||
		m.Retain.MinMessages != DefaultRetainMinMessages || m.Retain.Timeout != DefaultRetainTimeout {
		t.Fatalf("memory defaults: %+v", m)
	}
	if c.Router.Key != "rk" {
		t.Fatal("summary mode must resolve the router key even with the router off")
	}
	// No summary block: the summary model is the router's.
	if sm := m.Retain.Summary; sm.BaseURL != "https://api.example.com/v1" || sm.Model != c.Router.Model || sm.Key != "rk" || sm.KeyEnv != "ROOMD_ROUTER_KEY" {
		t.Fatalf("summary model %+v, want the router's", sm)
	}
}

func TestSummaryModelOverrides(t *testing.T) {
	withSumKey := map[string]string{"SUM_KEY": "sk"}
	for k, v := range withRouterKey {
		withSumKey[k] = v
	}
	tests := []struct {
		name, yaml                  string
		env                         map[string]string
		wantURL, wantModel, wantKey string
		wantErr                     string
	}{
		{"model only: router url and key", good + routerOn + memoryOn + "  retain:\n    summary: {model: big}\n", withRouterKey,
			"https://api.example.com/v1", "big", "rk", ""},
		{"all three, router off", good + memoryOn + "  retain:\n    summary: {base_url: \"http://llm:8000/v1\", model: big, key_env: SUM_KEY}\n", withSumKey,
			"http://llm:8000/v1", "big", "sk", ""},
		{"own key env, router on", good + routerOn + memoryOn + "  retain:\n    summary: {key_env: SUM_KEY}\n", withSumKey,
			"https://api.example.com/v1", "", "sk", ""},
		{"own key env missing", good + routerOn + memoryOn + "  retain:\n    summary: {key_env: SUM_KEY}\n", withRouterKey,
			"", "", "", "memory.retain.summary.key_env"},
		{"bad own url", good + routerModelOnly + memoryOn + "  retain:\n    summary: {base_url: llm:8000}\n", withRouterKey,
			"", "", "", "memory.retain.summary.base_url"},
		{"no model anywhere", good + memoryOn + "  retain:\n    summary: {base_url: \"http://llm:8000/v1\", key_env: SUM_KEY}\n", withSumKey,
			"", "", "", "router.model"},
		{"transcript mode ignores it", good + memoryOn + "  retain:\n    mode: transcript\n    summary: {base_url: nope}\n", allEnv,
			"nope", "", "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, err := Parse([]byte(tt.yaml), env(tt.env))
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err %v, want it to mention %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			sm := c.Memory.Retain.Summary
			wantModel := tt.wantModel
			if wantModel == "" && c.Memory.Retain.Mode == RetainSummary {
				wantModel = c.Router.Model
			}
			if sm.BaseURL != tt.wantURL || sm.Model != wantModel || sm.Key != tt.wantKey {
				t.Fatalf("summary model %+v, want %s %s %s", sm, tt.wantURL, wantModel, tt.wantKey)
			}
		})
	}
}

func TestMemoryConfigValidation(t *testing.T) {
	tests := []struct {
		name, yaml string
		env        map[string]string
		wantErr    string
	}{
		{"transcript mode needs no router", good + memoryOn + "  retain: {mode: transcript}\n", allEnv, ""},
		{"recall only needs no router", good + memoryOn + "  retain: {enabled: false}\n", allEnv, ""},
		{"summary needs router model", good + memoryOn, allEnv, "router.base_url"},
		{"summary needs router key", good + routerModelOnly + memoryOn, allEnv, "ROOMD_ROUTER_KEY"},
		{"summary with router on", good + routerOn + memoryOn, withRouterKey, ""},
		{"bad url", good + routerModelOnly + "memory:\n  enabled: true\n  api_url: localhost:8888\n", withRouterKey, "memory.api_url"},
		{"bad budget", good + routerModelOnly + memoryOn + "  recall: {budget: huge}\n", withRouterKey, "memory.recall.budget"},
		{"bad mode", good + routerModelOnly + memoryOn + "  retain: {mode: diary}\n", withRouterKey, "memory.retain.mode"},
		{"bad idle", good + routerModelOnly + memoryOn + "  retain: {idle_minutes: -5}\n", withRouterKey, "idle_minutes"},
		{"bad min messages", good + routerModelOnly + memoryOn + "  retain: {min_messages: -1}\n", withRouterKey, "min_messages"},
		{"bad min score", good + routerModelOnly + memoryOn + "  recall: {min_score: 2}\n", withRouterKey, "min_score"},
		{"bad recall timeout", good + routerModelOnly + memoryOn + "  recall: {timeout: -1s}\n", withRouterKey, "recall.timeout"},
		{"bad bank", good + routerModelOnly + memoryOn + "  bank_id: \"a b\"\n", withRouterKey, "bank_id"},
		{"missing api key env", good + routerModelOnly + memoryOn + "  api_key_env: HS_KEY\n", withRouterKey, "HS_KEY"},
		{"unknown field", good + routerModelOnly + memoryOn + "  recal: {}\n", withRouterKey, "recal"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Parse([]byte(tt.yaml), env(tt.env))
			switch {
			case tt.wantErr == "" && err != nil:
				t.Fatalf("unexpected error: %v", err)
			case tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr)):
				t.Fatalf("err %v, want it to mention %q", err, tt.wantErr)
			}
		})
	}
}

// group_words: absent means the defaults, [] turns group address off, and a
// list replaces the defaults.
func TestGroupWords(t *testing.T) {
	tests := []struct {
		yaml string
		want []string
	}{
		{"", roster.DefaultGroupWords},
		{"group_words: []\n", []string{}},
		{"group_words: [你们, folks]\n", []string{"你们", "folks"}},
	}
	for _, tt := range tests {
		c, err := Parse([]byte(good+tt.yaml), env(allEnv))
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(c.GroupWords, tt.want) || c.GroupWords == nil {
			t.Errorf("%q: group words %v, want %v", tt.yaml, c.GroupWords, tt.want)
		}
	}
}

// router.log_file resolves against the config file's folder.
func TestRouterLogFileIsRelativeToConfig(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "rules"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "rules", "rules.md"), []byte("rules"), 0o600); err != nil {
		t.Fatal(err)
	}
	y := good + "router: { enabled: true, base_url: http://x/v1, model: m, key_env: RK, log_file: calls.jsonl }\n"
	path := filepath.Join(dir, "roomd.yaml")
	if err := os.WriteFile(path, []byte(y), 0o600); err != nil {
		t.Fatal(err)
	}
	for k, v := range allEnv {
		t.Setenv(k, v)
	}
	t.Setenv("RK", "rk")
	c, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if c.Router.LogFile != filepath.Join(dir, "calls.jsonl") {
		t.Fatalf("log_file %q", c.Router.LogFile)
	}
}

const nativeBot = `  eve:
    display: Eve
    mxid: "@eve:example.com"
    access_token_env: T_EVE
    backend: native
    native:
      base_url: https://api.example.com/v1
      model: flash
      key_env: K_EVE
      persona_file: personas/eve.md
`

var withEve = func() map[string]string {
	m := map[string]string{"T_EVE": "te", "K_EVE": "ke"}
	for k, v := range allEnv {
		m[k] = v
	}
	return m
}()

// The old shape: a native bot becomes a seated native agent with its own
// provider; its workers become delegates_to with the delegation tools.
func TestLegacyNativeBot(t *testing.T) {
	c, err := Parse([]byte(good+nativeBot), env(withEve))
	if err != nil {
		t.Fatal(err)
	}
	if c.Agents["ada"].Backend != BackendHermes {
		t.Fatalf("ada backend %q, want the hermes default", c.Agents["ada"].Backend)
	}
	v := c.Agents["eve"]
	if v.Backend != BackendNative || v.Native.P.Key != "ke" || v.Native.P.BaseURL != "https://api.example.com/v1" ||
		v.Native.Temperature != nil || v.Native.MaxTokens != 0 || v.Native.PromptFile != "personas/eve.md" || len(v.Tools) != 0 ||
		v.Native.History != (NativeHistory{MaxMessages: DefaultNativeMaxMessages, DropTo: DefaultNativeDropTo}) {
		t.Fatalf("eve %+v native %+v", v, v.Native)
	}
	want := []string{"bots (now agents with a seat)", "bots.*.native.base_url and key_env (now a providers entry, named by native.provider)",
		"bots.*.native.persona_file (now native.prompt_file)"}
	if !slices.Equal(c.LegacyKeys, want) {
		t.Fatalf("legacy keys %q", c.LegacyKeys)
	}
}

func TestLegacyNativeBotRejects(t *testing.T) {
	tests := []struct{ name, yaml, wantErr string }{
		{"unknown backend", strings.Replace(nativeBot, "backend: native", "backend: pi", 1), `backend "pi" must be hermes or native`},
		{"native without block", strings.SplitAfter(nativeBot, "backend: native\n")[0], "agents.eve.native is required"},
		{"native with hermes block", nativeBot + "    hermes: { base_url: http://x, key_env: K_EVE }\n", "not a hermes block"},
		{"hermes with native block", strings.Replace(nativeBot, "    backend: native\n", "    hermes: { base_url: http://x, key_env: K_EVE }\n", 1), "needs backend: native"},
		{"no model", strings.Replace(nativeBot, "      model: flash\n", "", 1), "native.model is required"},
		{"bad url", strings.Replace(nativeBot, "https://api.example.com/v1", "api.example.com", 1), "providers.eve.base_url"},
		{"no persona", strings.Replace(nativeBot, "      persona_file: personas/eve.md\n", "", 1), "prompt_file is required"},
		{"missing key", strings.Replace(nativeBot, "K_EVE", "K_NOPE", 1), "K_NOPE is not set"},
		{"drop_to too big", nativeBot + "      history: { max_messages: 20, drop_to: 20 }\n", "drop_to < max_messages"},
		{"temperature", nativeBot + "      temperature: 3\n", "temperature"},
		{"unknown field", nativeBot + "      tools: []\n", "tools"},
		{"one tool round", nativeBot + "      max_tool_rounds: 1\n", "max_tool_rounds"},
		{"undefined worker", nativeBot + "      workers: [general]\n", `"general" is not defined`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Parse([]byte(good+tt.yaml), env(withEve))
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("err = %v, want containing %q", err, tt.wantErr)
			}
		})
	}
}

const workersBlock = `workers:
  general:
    description: "Looks things up."
    base_url: http://127.0.0.1:8642/p/worker
    key_env: K_WORKER
    instructions_file: rules/worker.md
tasks:
  poll_every: 2s
`

func TestLegacyWorkers(t *testing.T) {
	e := map[string]string{"K_WORKER": "kw"}
	for k, v := range withEve {
		e[k] = v
	}
	c, err := Parse([]byte(good+nativeBot+"      workers: [general]\n"+workersBlock), env(e))
	if err != nil {
		t.Fatal(err)
	}
	eve := c.Agents["eve"]
	if eve.Native.MaxToolRounds != DefaultMaxToolRounds || eve.MaxOpenTasks != DefaultMaxOpenTasks ||
		!slices.Equal(eve.DelegatesTo, []string{"general"}) || !slices.Equal(eve.Tools, delegationSet) {
		t.Fatalf("eve %+v", eve)
	}
	wk := c.Agents["general"]
	if wk.Name != "general" || wk.Seated() || wk.Backend != BackendHermes || wk.Hermes.Key != "kw" || wk.Timeout != DefaultAgentTimeout {
		t.Fatalf("worker %+v", wk)
	}
	if c.Delegation != (Delegation{PollEvery: 2 * time.Second, ResultInlineChars: DefaultResultInlineChars,
		ResultMaxChars: DefaultResultMaxChars, MaxDepth: DefaultMaxDepth}) {
		t.Fatalf("delegation %+v", c.Delegation)
	}
	if !slices.Contains(c.LegacyKeys, "workers (now agents without a seat)") || !slices.Contains(c.LegacyKeys, "tasks (now delegation)") {
		t.Fatalf("legacy keys %q", c.LegacyKeys)
	}

	bad := []struct{ name, yaml, wantErr string }{
		{"bad name", strings.Replace(workersBlock, "  general:", "  General:", 1), "must match"},
		{"bad type", strings.Replace(workersBlock, "    description", "    type: pi\n    description", 1), `type "pi"`},
		{"no description", strings.Replace(workersBlock, "    description: \"Looks things up.\"\n", "", 1), "description is required"},
		{"no key", strings.Replace(workersBlock, "K_WORKER", "K_NOPE", 1), "K_NOPE is not set"},
		{"inline over max", workersBlock + "  result_inline_chars: 9000\n", "result_inline_chars <= result_max_chars"},
		{"same name as a bot", strings.Replace(workersBlock, "  general:", "  ada:", 1), "workers.ada: a bot has the same name"},
	}
	for _, tt := range bad {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Parse([]byte(good+nativeBot+"      workers: [general]\n"+tt.yaml), env(e))
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("err = %v, want containing %q", err, tt.wantErr)
			}
		})
	}
}

// Load reads the prompt file, relative to the config's folder.
func TestNativePromptFile(t *testing.T) {
	for k, v := range withEve {
		t.Setenv(k, v)
	}
	write := func(t *testing.T, dir, name, s string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	dir := t.TempDir()
	write(t, dir, "rules/rules.md", "rules")
	write(t, dir, "roomd.yaml", good+nativeBot)
	if _, err := Load(filepath.Join(dir, "roomd.yaml")); err == nil || !strings.Contains(err.Error(), "agents.eve.native.prompt_file") {
		t.Fatalf("missing prompt file: err = %v", err)
	}
	write(t, dir, "personas/eve.md", "  \n")
	if _, err := Load(filepath.Join(dir, "roomd.yaml")); err == nil || !strings.Contains(err.Error(), "is empty") {
		t.Fatalf("empty prompt file: err = %v", err)
	}
	write(t, dir, "personas/eve.md", "You are Eve.\n")
	c, err := Load(filepath.Join(dir, "roomd.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if n := c.Agents["eve"].Native; n.Prompt != "You are Eve." || n.PromptFile != filepath.Join(dir, "personas/eve.md") {
		t.Fatalf("prompt %q from %s", n.Prompt, n.PromptFile)
	}
}
