// Package model is the one context the model sees, over Mainplane's
// provider package: the instructions, then each tick's input and the reply to
// it. On OpenAI the provider keeps a WebSocket and sends only what is new,
// chained to the last response.
package model

import (
	"cmp"
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/mainplane-ai/mainplane/pkg/catalog"
	"github.com/mainplane-ai/mainplane/pkg/provider"
	"github.com/mainplane-ai/mainplane/pkg/statefile"
)

type Model struct {
	Cost    catalog.Cost   // USD per million tokens
	Failed  func(*Trouble) // gets each failed attempt that Send will try again
	Once    bool           // Send does not try again
	from    Source
	refused bool // the vendor refused the key: read it again before the next request
	conn    provider.Conn
	req     provider.Request
}

// New starts a context with instructions. params are the vendor's request
// fields, such as the service tier and reasoning effort.
func New(from Source, params map[string]json.RawMessage, cost catalog.Cost, instructions string) *Model {
	m := &Model{Cost: cost, Failed: func(*Trouble) {}, from: from, req: provider.Request{Model: from.Preset.Model, Key: "opendive-" + statefile.NewID(), Params: params}}
	m.add(statefile.System, "text/plain", []byte(instructions))
	// A record that is not System ends the instructions; the provider skips Start.
	m.add(statefile.Start, "", nil)
	return m
}

func (m *Model) add(kind statefile.Kind, typ string, body []byte) {
	h := statefile.Header{N: len(m.req.Context) + 1, Kind: kind, ID: statefile.NewID(), Time: time.Now().UTC(), Len: len(body), Type: typ}
	m.req.Context = append(m.req.Context, statefile.Record{Header: h, Body: body})
}

// Rebuild keeps the instructions, which stay a cached prefix, and the last
// keep ticks with each image replaced by a short text, so the model still
// sees its own recent replies. Their thinking goes: Anthropic signs it for one
// conversation and refuses it in another. The next Send sends the context whole.
func (m *Model) Rebuild(keep int) {
	c := m.req.Context
	from, steps := 2, 0
	for i := len(c) - 1; i >= 2; i-- {
		if c[i].Kind == statefile.Step {
			if steps++; steps > keep {
				from = i + 1
				break
			}
		}
	}
	kept := slices.Clone(c[from:])
	m.req.Context = c[:2:2]
	for _, r := range kept {
		if r.Kind == statefile.Thinking {
			continue
		}
		if r.Type == "image/jpeg" {
			m.add(statefile.System, "text/plain", []byte("(an older frame, dropped)"))
			continue
		}
		r.N = len(m.req.Context) + 1
		m.req.Context = append(m.req.Context, r)
	}
}

// Reply is how a reply went: when the provider created the response, when its
// first text came, and its usage.
type Reply struct {
	Created, First time.Time
	Usage          statefile.Usage
}

// Part is a piece of a request's input: text, or a JPEG.
type Part struct {
	Text string
	JPEG []byte
}

// Send adds the parts in order, then streams the reply and calls line with
// each complete line as it arrives. Its error is a *Trouble.
func (m *Model) Send(ctx context.Context, parts []Part, line func(string)) (Reply, error) {
	for _, p := range parts {
		if p.JPEG != nil {
			m.add(statefile.System, "image/jpeg", p.JPEG)
		} else {
			m.add(statefile.System, "text/plain", []byte(p.Text))
		}
	}
	if m.from.agy != nil {
		text, r, err := m.from.agy.Send(ctx, m.req.Context, line)
		if text != "" {
			m.add(statefile.Text, "text/plain", []byte(text))
		}
		m.add(statefile.Step, "", nil)
		if err != nil {
			return r, m.from.trouble(err.Error())
		}
		return r, nil
	}
	var r Reply
	var buf strings.Builder
	m.req.Created = func() { r.Created = time.Now() }
	m.req.Delta = func(s string) {
		if r.First.IsZero() {
			r.First = time.Now()
		}
		buf.WriteString(s)
		for {
			l, rest, ok := strings.Cut(buf.String(), "\n")
			if !ok {
				break
			}
			buf.Reset()
			buf.WriteString(rest)
			if l = strings.TrimSpace(l); l != "" {
				line(l)
			}
		}
	}
	if m.refused {
		m.from.Provider.Key, m.refused = m.from.key(), false
	}
	var out []statefile.Record
	var last *Trouble
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	h, err := m.from.Provider.Step(ctx, &m.conn, m.req, func(rec statefile.Record) {
		if rec.Kind != statefile.System {
			out = append(out, rec)
			return
		}
		// The provider's note on a failed attempt, before it tries again.
		if last = m.from.trouble(string(rec.Body)); last.Stop || m.Once {
			cancel()
			return
		}
		m.Failed(last)
	})
	if l := strings.TrimSpace(buf.String()); l != "" {
		line(l)
	}
	// claude-code streams no text: its lines come with the whole reply.
	streamed := !r.First.IsZero()
	for _, rec := range out {
		if !streamed && rec.Kind == statefile.Text {
			r.First = time.Now()
			for _, l := range strings.Split(string(rec.Body), "\n") {
				if l = strings.TrimSpace(l); l != "" {
					line(l)
				}
			}
		}
	}
	// An empty reply is no assistant turn: on OpenAI's socket the provider
	// would merge the next tick's input into this one and lose the chain. A
	// newline keeps the turn. Other vendors take the whole context each time,
	// and Anthropic refuses a blank text. Claude Code drops a turn of thinking
	// alone from its transcript, so the next request could not resume there and
	// would fail: such a turn is dropped here too.
	if !slices.ContainsFunc(out, func(r statefile.Record) bool { return r.Kind == statefile.Text }) {
		if m.from.Provider.Socket {
			m.add(statefile.Text, "text/plain", []byte("\n"))
		} else if m.from.Provider.Envelope.Name() == "claude-code" {
			out = nil
		}
	}
	for _, rec := range out {
		rec.N = len(m.req.Context) + 1
		m.req.Context = append(m.req.Context, rec)
	}
	m.add(statefile.Step, "", nil)
	if err != nil {
		if ctx.Err() == nil || last == nil {
			last = m.from.trouble(err.Error())
		}
		m.refused = last.Fix != ""
		return r, last
	}
	r.Usage = *h.Usage
	return r, nil
}

// USD is a reply's cost at the preset's prices.
func (m *Model) USD(u statefile.Usage) float64 {
	c := m.Cost
	return (float64(u.Input)*c.Input + float64(u.CacheRead)*c.CacheRead + float64(u.CacheWrite)*c.CacheWrite + float64(u.Output)*c.Output) / 1e6
}

// own are the models OpenDive offers that the catalog does not have.
var own = map[string]catalog.Preset{
	"google/gemini-4-hydrogen": {
		Name: "Gemini 4 Hydrogen", Provider: "google", Model: "gemini-4-hydrogen",
		Params:   map[string]json.RawMessage{},
		Cost:     catalog.Cost{Input: 1.5, Output: 7.5, CacheRead: 0.075},
		Settings: []catalog.Setting{{Name: "effort", Values: []catalog.Value{{Name: "low", Params: map[string]json.RawMessage{"generationConfig": json.RawMessage(`{"thinkingConfig":{"thinkingLevel":"low"}}`)}}}}},
	},
}

// Source is where a model's replies come from.
type Source struct {
	Provider provider.Provider
	Preset   catalog.Preset
	Name     string        // the vendor's, as people know it
	login    bool          // a subscription, not a key
	key      func() string // reads the key again
	agy      *agyClient    // optional Antigravity CLI (agy) ACP backend
}

//go:generate go run gen.go
//go:embed catalog.json
var builtIn []byte

var cat struct {
	sync.Mutex
	catalog.Catalog
}

// fetch is the catalog, read once. OpenDive must start without our server:
// when that fails or is slow, it uses the last catalog it got, from
// ~/.opendive/catalog.json, or else the small one built in.
func fetch(ctx context.Context) catalog.Catalog {
	cat.Lock()
	defer cat.Unlock()
	if cat.Presets != nil {
		return cat.Catalog
	}
	home, _ := os.UserHomeDir()
	saved := filepath.Join(home, ".opendive", "catalog.json")
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	got, err := catalog.Fetch(ctx)
	if err == nil && got.Presets != nil {
		b, _ := json.Marshal(got)
		os.MkdirAll(filepath.Dir(saved), 0o755)
		os.WriteFile(saved, b, 0o644)
	} else {
		fmt.Fprintln(os.Stderr, "opendive: no new model list, using an older one:", err)
		last, _ := os.ReadFile(saved)
		for _, b := range [][]byte{last, builtIn} {
			got = catalog.Catalog{}
			if json.Unmarshal(b, &got) == nil && got.Presets != nil {
				break
			}
		}
	}
	cat.Catalog = got
	return got
}

// Open finds id, a preset of the Mainplane catalog such as
// "anthropic/claude-haiku-5-5" or one of own, and builds its provider: a
// subscription with its login in logins/<provider>, any other with
// key(provider). Its error is a *Trouble.
func Open(ctx context.Context, id string, key func(provider string) string, logins string) (Source, error) {
	if _, ok := parseAgyModel(id); ok {
		return openAgy(id)
	}
	cat := fetch(ctx)
	pr, ok := own[id]
	if !ok {
		pr, ok = cat.Presets[id]
	}
	if !ok {
		return Source{}, &Trouble{Text: "There is no model " + id + ".", Raw: fmt.Sprintf("it is not in %s; models: %s", catalog.URL, strings.Join(cat.Groups[catalog.SelfHosted], " ")), Stop: true}
	}
	c := cat.Providers[pr.Provider]
	s := Source{Preset: pr, Name: vendor(cat, pr.Provider), key: func() string { return key(pr.Provider) }}
	cfg := provider.Config{URL: c.URL, Region: os.Getenv("AWS_REGION"), Dir: filepath.Join(logins, pr.Provider)}
	if _, s.login = provider.Logins[c.Shape]; s.login {
		if _, err := os.Stat(cfg.Dir); err != nil {
			return s, &Trouble{Text: fmt.Sprintf("Not logged in to %s. Run %s.", s.Name, s.fix()), Fix: s.fix(), Stop: true}
		}
	} else if cfg.Key = s.key(); cfg.Key == "" {
		return s, &Trouble{Text: fmt.Sprintf("OpenDive needs your %s API key. Run %s.", s.Name, s.fix()), Fix: s.fix(), Stop: true}
	}
	s.Provider = provider.Shapes[c.Shape](cfg)
	s.Provider.Session = cmp.Or(c.Session, s.Provider.Session)
	return s, nil
}

// vendor is the name of provider id's company, for "NAME API key".
func vendor(cat catalog.Catalog, id string) string {
	return strings.TrimSuffix(cat.Providers[id].Name, " API")
}

// ForKey is the vendor's name and a cheap model of provider id, to try a key with.
func ForKey(ctx context.Context, id string) (name, model string, err error) {
	cat := fetch(ctx)
	c, ok := cat.Providers[id]
	if _, login := provider.Logins[c.Shape]; login {
		return "", "", fmt.Errorf("%s takes a login, not a key: run login %s", id, id)
	}
	for _, k := range slices.Sorted(maps.Keys(cat.Presets)) {
		if p := cat.Presets[k]; p.Provider == id && (model == "" || p.Cost.Output < cat.Presets[model].Cost.Output) {
			model = k
		}
	}
	if !ok || model == "" {
		return "", "", fmt.Errorf("there is no provider %s; providers: %s", id, strings.Join(slices.Sorted(maps.Keys(cat.Providers)), " "))
	}
	return vendor(cat, id), model, nil
}

// Login signs in to the subscription of provider id into logins/<id>, the
// way the Mainplane harness does: show tells the user what to open, and paste
// gets what they paste back.
func Login(ctx context.Context, id, logins string, show func(provider.Prompt), paste <-chan string) error {
	if low := strings.ToLower(strings.TrimSpace(id)); low == "agy" || low == "antigravity" {
		return loginAgy(ctx)
	}
	cat := fetch(ctx)
	login, ok := provider.Logins[cat.Providers[id].Shape]
	if !ok {
		return fmt.Errorf("%s has no login; logins: %s", id, strings.Join(slices.Sorted(maps.Keys(provider.Logins)), " "))
	}
	dir := filepath.Join(logins, id)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	return login(ctx, dir, show, paste)
}
