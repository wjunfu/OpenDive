// Package tick is the live loop: two machines, each as fast as it can. The
// tick machine records the world in fixed periods and processes each period
// into what the model gets, which may be nothing. The request machine sends
// every processed tick that is ready, all in one request, whenever no request
// is in flight; each command line of the reply runs the moment it is
// complete. The queue of processed ticks is the handoff between them: a model
// that takes input while it writes would read the same queue.
package tick

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Alezander9/OpenDive/capture"
	"github.com/Alezander9/OpenDive/command"
	"github.com/Alezander9/OpenDive/input"
	"github.com/Alezander9/OpenDive/log"
	"github.com/Alezander9/OpenDive/model"
	"github.com/Alezander9/OpenDive/speech"
)

// Tick is the raw data of one period.
type Tick struct {
	N          int
	Start, End time.Time
	Frames     []capture.Frame
	Zooms      []ZoomFrame
	Words      []speech.Words
	Lines      []string // for the model as they are: typed, did, error, user input, search
	Asked      bool     // the user typed or spoke
}

type Loop struct {
	Model  *model.Model
	Log    *log.Log
	Env    *command.Env
	State  func(acting bool)    // shows whether a reply streams
	Failed func(*model.Trouble) // shows why a request failed; nil when one works again
	Cap    int                  // the context is rebuilt past this many tokens; 0 never
	Period time.Duration        // the length of a tick

	mu      sync.Mutex
	raw     Tick
	queue   []*Processed // processed, not sent yet
	asked   bool         // the user has typed or spoken in this run, or since a refusal: before, no request is sent
	wake    chan struct{}
	changed chan struct{} // closed at the next frame
	cut     chan struct{} // closed at the user's next input
	skip    *bool         // set to skip the rest of the reply in flight
	acting  bool          // a reply streams or its lines run
	busy    int           // lines queued or running
	lines   chan line
	n       int // requests sent
	spent   float64
	tokens  int     // the context's size at the last reply
	latency float64 // ms from sending the last request with command lines to its first line
	lastJPG []byte  // the last frame sent
	memory  []string
	tasks   []task    // open, oldest first; while any is open the loop sends whenever it is free
	said    []string  // every text line sent, for search
	fresh   bool      // the model asked for a fresh context (newcontext)
	aside   []string  // errors that wait for the next input
	bad     bool      // the vendor refused the last request as it was: the next context is clean
	escAt   time.Time // the user's last escape
	by      string    // the user's input that cut the reply in flight, until it is shown
	notice  *time.Timer
}

type line struct {
	cmd  string
	rec  *log.Line
	skip *bool
	done func()
}

func New(m *model.Model, l *log.Log, env *command.Env, state func(bool), failed func(*model.Trouble)) *Loop {
	m.Failed = failed
	lp := &Loop{Model: m, Log: l, Env: env, State: state, Failed: failed, wake: make(chan struct{}, 1), changed: make(chan struct{}), cut: make(chan struct{}), lines: make(chan line, 64)}
	env.Changed = func() <-chan struct{} { lp.mu.Lock(); defer lp.mu.Unlock(); return lp.changed }
	env.Cut = func() <-chan struct{} { lp.mu.Lock(); defer lp.mu.Unlock(); return lp.cut }
	env.Memory = lp.memoryVerb
	env.Line = lp.Line
	env.Zoom = lp.Zoom
	return lp
}

// Frame adds a captured frame.
func (l *Loop) Frame(f capture.Frame) {
	l.mu.Lock()
	l.raw.Frames = append(l.raw.Frames, f)
	close(l.changed)
	l.changed = make(chan struct{})
	l.mu.Unlock()
}

// Zoom queues a one-shot native-resolution local crop for the next tick
// without changing the global frame coordinate space or overwriting lastJPG.
func (l *Loop) Zoom(jpeg []byte, meta string) {
	l.mu.Lock()
	l.raw.Zooms = append(l.raw.Zooms, ZoomFrame{JPEG: jpeg, Meta: meta})
	l.mu.Unlock()
}

// Words adds recognized speech.
func (l *Loop) Words(w speech.Words) {
	l.mu.Lock()
	l.raw.Words = append(l.raw.Words, w)
	l.raw.Asked = l.raw.Asked || strings.TrimSpace(w.Text) != ""
	l.mu.Unlock()
}

// Line adds a line for the model.
func (l *Loop) Line(s string) {
	l.mu.Lock()
	l.raw.Lines = append(l.raw.Lines, s)
	l.mu.Unlock()
}

// Typed adds what the user typed.
func (l *Loop) Typed(s string) {
	l.mu.Lock()
	l.raw.Lines, l.raw.Asked = append(l.raw.Lines, "typed: "+s), true
	l.mu.Unlock()
}

// User reports the user's own mouse or key event. The user wins: the rest of
// a reply in flight is skipped and holds are released.
func (l *Loop) User(kind string) {
	if kind == "move" {
		return // the user's own pointer moves are neither an instruction nor a reason to stop
	}
	l.mu.Lock()
	if kind == "escape" { // escape twice within a second is the stop button, as in Skydive
		twice := time.Since(l.escAt) < time.Second
		l.escAt, kind = time.Now(), "key"
		if twice {
			l.mu.Unlock()
			l.StopTasks()
			return
		}
	}
	acting := (l.acting || l.busy > 0) && l.skip != nil && !*l.skip
	if acting {
		*l.skip, l.by = true, kind
	}
	close(l.cut)
	l.cut = make(chan struct{})
	l.mu.Unlock()
	held := len(input.Held()) > 0
	if held {
		input.ReleaseAll()
	}
	if acting || held {
		l.Log.Event("interrupted", map[string]any{"by": kind})
		l.Line("user input (" + kind + "): the rest of your reply was skipped, all holds released")
	} else {
		l.Line("user input (" + kind + ")")
	}
}

// Run runs both machines until ctx ends.
func (l *Loop) Run(ctx context.Context) {
	go l.runner()
	go l.requests(ctx)
	l.ticks(ctx)
}

// ticks is the tick machine: on a fixed clock it ends the period being
// recorded, which starts the next, and processes the ended one.
func (l *Loop) ticks(ctx context.Context) {
	c := time.NewTicker(l.Period)
	defer c.Stop()
	start, prev := time.Now(), (*Processed)(nil)
	for n := 1; ; n++ {
		select {
		case <-ctx.Done():
			return
		case end := <-c.C:
			l.mu.Lock()
			t := l.raw
			l.raw = Tick{}
			l.mu.Unlock()
			t.N, t.Start, t.End, start = n, start, end, end
			p := process(t, prev)
			p.Done, prev = time.Now(), p
			l.mu.Lock()
			if p.Empty() && len(l.tasks) > 0 && !l.acting && l.busy == 0 && len(l.queue) == 0 {
				p.Text = []string{"no changes"} // an open task keeps the loop going
			}
			if !p.Empty() {
				p.Text, l.aside = append(l.aside, p.Text...), nil
			}
			l.mu.Unlock()
			rec := &log.Tick{Kind: "tick", N: n, Start: l.Log.Ms(t.Start), End: l.Log.Ms(t.End), Done: l.Log.Ms(p.Done), Frames: len(t.Frames), Text: strings.Join(p.Text, "\n")}
			for _, j := range p.JPEGs {
				rec.Images = append(rec.Images, l.Log.Frame(j))
			}
			l.Log.Write(rec)
			if p.Empty() {
				continue
			}
			l.mu.Lock()
			if !l.asked { // only the newest frame waits for the user's first words
				if l.asked = t.Asked; l.asked {
					l.Env.Overlay.Hint("")
				} else {
					p.Text = nil
				}
				if len(p.JPEGs) > 0 {
					l.queue = nil
				}
			}
			if !p.Empty() {
				l.queue = append(l.queue, p)
			}
			l.mu.Unlock()
			select {
			case l.wake <- struct{}{}:
			default:
			}
		}
	}
}

// requests is the request machine: whenever ticks are ready, it sends them
// all in one request and streams the reply. It sends nothing before the user
// has typed or spoken: with no request to act on, the model can invent one.
func (l *Loop) requests(ctx context.Context) {
	for {
		l.mu.Lock()
		var q []*Processed
		if l.asked {
			q, l.queue = l.queue, nil
		}
		l.acting = len(q) > 0
		l.mu.Unlock()
		if len(q) == 0 {
			l.State(false)
			select {
			case <-ctx.Done():
				return
			case <-l.wake:
			}
			continue
		}
		l.State(true)
		l.send(ctx, q)
	}
}

// send sends ticks as one request: each tick's label and lines, then its
// frame. It returns when the reply has ended; its lines may still run.
func (l *Loop) send(ctx context.Context, q []*Processed) {
	var parts []model.Part
	rec := &log.Request{Kind: "request"}
	l.mu.Lock()
	fresh := l.fresh
	l.fresh = false
	l.mu.Unlock()
	if l.Cap > 0 && l.tokens > l.Cap || fresh || l.bad {
		keep := keepRequests
		if l.bad {
			keep = 1 // the input of the refused request
		}
		l.Model.Rebuild(keep)
		rec.Rebuilt, l.tokens = true, 0
		parts = append(parts, model.Part{Text: strings.Join(l.recap(), "\n")})
		if !slices.ContainsFunc(q, func(p *Processed) bool { return len(p.JPEGs) > 0 }) && l.lastJPG != nil {
			parts = append(parts, model.Part{JPEG: l.lastJPG})
		}
	}
	if l.Cap > 0 {
		parts = append(parts, model.Part{Text: fmt.Sprintf("context left %d of %d tokens", max(0, l.Cap-l.tokens), l.Cap)})
	}
	for _, p := range q {
		rec.Ticks = append(rec.Ticks, p.N)
		parts = append(parts, model.Part{Text: strings.Join(append([]string{fmt.Sprintf("tick +%.2fs", p.End.Sub(l.Log.Start).Seconds())}, p.Text...), "\n")})
		for _, j := range p.JPEGs {
			parts, l.lastJPG = append(parts, model.Part{JPEG: j}), j
		}
		for _, z := range p.Zooms {
			parts = append(parts, model.Part{Text: z.Meta}, model.Part{JPEG: z.JPEG})
		}
	}
	if slices.ContainsFunc(q, func(p *Processed) bool { return p.Asked }) {
		l.Env.Overlay.Working(true)
	}
	l.n++
	rec.N = l.n
	skip := false
	l.mu.Lock()
	for _, p := range q {
		l.said = append(l.said, p.Text...)
	}
	l.skip = &skip
	l.mu.Unlock()
	var wg sync.WaitGroup
	var mu sync.Mutex // rec.Lines grows here while the runner fills in earlier ones
	rec.Sent = l.Log.Ms(time.Now())
	var block []string // a sh << block, until its end line
	r, err := l.Model.Send(ctx, parts, func(s string) {
		if t := strings.TrimSpace(s); block != nil || t == "sh <<" {
			if block = append(block, s); t != "end" {
				return
			}
			s, block = strings.Join(block, "\n"), nil
		}
		mu.Lock()
		lr := &log.Line{Text: s, Done: l.Log.Ms(time.Now())}
		rec.Lines = append(rec.Lines, lr)
		mu.Unlock()
		wg.Add(1)
		l.mu.Lock()
		l.busy++
		l.mu.Unlock()
		l.lines <- line{cmd: s, rec: lr, skip: &skip, done: wg.Done}
	})
	rec.End, rec.Created, rec.First = l.Log.Ms(time.Now()), l.Log.Ms(r.Created), l.Log.Ms(r.First)
	if block != nil {
		l.Line(fmt.Sprintf("error: sh << (%d lines): the reply ended before its end line; it did not run", len(block)-1))
	}
	var t *model.Trouble
	if errors.As(err, &t) {
		rec.Err = t.Error()
		if t.Bad && !l.bad { // once more at once, with a clean context
			l.Line("error: the last request failed: go on with what the user asked")
			t = nil
		} else if t.Stop { // no request at every tick: the next one goes when the user asks again
			l.mu.Lock()
			l.asked = false
			l.mu.Unlock()
		}
	}
	l.bad = rec.Err != "" && (l.bad || t == nil)
	l.Failed(t)
	u := r.Usage
	rec.Input, rec.Cached, rec.Output, rec.USD = u.Input+u.CacheWrite, u.CacheRead, u.Output, l.Model.USD(u)
	l.tokens = rec.Input + rec.Cached + rec.Output
	l.spent += rec.USD
	mu.Lock()
	quiet := len(rec.Lines) == 0
	if !quiet { // latency: sent to the first command line
		l.latency = rec.Lines[0].Done - rec.Sent
	}
	mu.Unlock()
	if quiet { // the model has nothing more to do now
		l.Env.Overlay.Working(false)
	}
	l.Env.Overlay.Stats(l.spent, l.latency)
	go func() { // the record is complete when its lines have run
		wg.Wait()
		mu.Lock()
		l.Log.Write(rec)
		mu.Unlock()
	}()
}

// keepRequests is how many of the last requests a rebuilt context keeps.
const keepRequests = 8

// recap opens a rebuilt context with what the dropped requests held that
// still matters: memory, and the notes of the tasks the model keeps.
func (l *Loop) recap() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	r := []string{"context rebuilt: older ticks were dropped"}
	for _, m := range l.memory {
		r = append(r, "memory: "+m)
	}
	for _, t := range l.tasks {
		r = append(r, fmt.Sprintf("task #%s %s", t.id, t.title))
		for _, s := range t.notes {
			r = append(r, fmt.Sprintf("note #%s %s", t.id, s))
		}
	}
	return r
}

// runner runs reply lines one at a time, in order.
func (l *Loop) runner() {
	for ln := range l.lines {
		var err error
		if *ln.skip {
			err = fmt.Errorf("skipped")
		} else if c, perr := command.Parse(ln.cmd); perr != nil {
			err = perr
		} else {
			err = command.Run(c, l.Env)
		}
		ln.rec.Ran = l.Log.Ms(time.Now())
		shown := ln.cmd
		if n := strings.Count(shown, "\n"); n > 0 { // a sh block
			shown = fmt.Sprintf("sh << (%d lines)", n-1)
		}
		switch {
		case err == nil:
			l.Line("did: " + shown)
		case *ln.skip:
			ln.rec.Err = "skipped"
			l.showCut()
		default:
			ln.rec.Err = err.Error()
			l.failedLine("error: "+shown+": "+err.Error(), errors.Is(err, command.ErrUnknown))
		}
		if h := input.Held(); len(h) > 0 {
			l.Line("held: " + strings.Join(h, ", "))
		}
		l.mu.Lock()
		l.busy--
		l.mu.Unlock()
		ln.done()
	}
}

// failedLine tells the model that a line failed. Prose instead of a command
// (unknown) starts no request while no task is open: the answer could be prose
// again, without end.
func (l *Loop) failedLine(s string, unknown bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if unknown && len(l.tasks) == 0 {
		l.aside = append(l.aside, s)
	} else {
		l.raw.Lines = append(l.raw.Lines, s)
	}
}

// showCut says for a moment that the user's own input cancelled what the model
// was about to do; without it the user sees only silence.
func (l *Loop) showCut() {
	l.mu.Lock()
	defer l.mu.Unlock()
	what := map[string]string{"key": "key press", "click": "click", "scroll": "scrolling"}[l.by]
	if l.by = ""; what == "" {
		return
	}
	l.Env.Overlay.Hint("Your " + what + " cancelled its last step")
	if l.notice != nil {
		l.notice.Stop()
	}
	l.notice = time.AfterFunc(3*time.Second, func() { l.Env.Overlay.Hint("") })
}

// StopTasks is the user's stop button: all tasks close, the rest of the
// reply in flight is skipped and holds are released.
func (l *Loop) StopTasks() {
	l.mu.Lock()
	l.tasks, l.by = nil, ""
	if l.skip != nil {
		*l.skip = true
	}
	l.mu.Unlock()
	l.Env.Overlay.Task("", nil)
	l.Env.Overlay.Working(false)
	input.ReleaseAll()
	command.StopShells()
	l.Line("user stopped all tasks")
}

// memoryVerb runs the commands that change the loop's own state.
func (l *Loop) memoryVerb(c command.Cmd) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	id, text, _ := strings.Cut(strings.TrimPrefix(c.Text, "#"), " ")
	i := slices.IndexFunc(l.tasks, func(t task) bool { return t.id == id })
	switch c.Verb {
	case "stop":
		if l.skip != nil {
			*l.skip = true
		}
		go input.ReleaseAll()
	case "task":
		if i < 0 {
			l.tasks, i = append(l.tasks, task{id: id}), len(l.tasks)
		}
		l.tasks[i].title = text
	case "done", "dismiss":
		if i < 0 {
			return fmt.Errorf("no open task #%s", id)
		}
		l.tasks = slices.Delete(l.tasks, i, i+1)
	case "note":
		if i < 0 {
			return fmt.Errorf("no open task #%s", id)
		}
		l.tasks[i].notes = append(l.tasks[i].notes, text)
		l.tasks[i].notes = l.tasks[i].notes[max(0, len(l.tasks[i].notes)-8):]
	case "memorize":
		l.memory = append(l.memory, c.Text)
	case "newcontext":
		l.fresh = true
	case "search":
		var hits []string
		for _, s := range l.said {
			if strings.Contains(strings.ToLower(s), strings.ToLower(c.Text)) {
				hits = append(hits, s)
			}
		}
		go l.Line("search " + c.Text + ":\n" + strings.Join(hits[max(0, len(hits)-10):], "\n"))
	}
	if len(l.tasks) > 0 {
		l.Env.Overlay.Task(l.tasks[0].title, l.StopTasks) // the oldest open task is the one shown
	} else {
		l.Env.Overlay.Task("", nil)
	}
	return nil
}

// task is a task the model keeps open: a short title the user sees, and notes for the rebuild recap.
type task struct {
	id, title string
	notes     []string
}
