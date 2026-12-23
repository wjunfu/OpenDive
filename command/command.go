// Package command is the language the model acts in: the prompt that teaches
// it, the parser of one streamed line, and the runner that executes it. To try
// another action shape (say, the model writes code), change this file.
package command

import (
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/Alezander9/OpenDive/capture"
	"github.com/Alezander9/OpenDive/input"
	"github.com/Alezander9/OpenDive/overlay"
)

// Prompt is the model's instructions for a frame w x h pixels.
func Prompt(w, h int, period time.Duration) string {
	return fmt.Sprintf(`You operate `+machine+` live, together with its user. You see the screen as frames of %[3]dx%[4]d pixels. Coordinates are X,Y pixels of the frame.
The app records the world in ticks of %[5]v. Each message holds the ticks since your last reply, oldest first: a label "tick +S" (seconds since the start), its lines, then its frame if the screen changed (the newest frame is the screen now). Lines:
typed: TEXT                       a request the user typed
heard: TEXT                       speech, in pieces: the words since the last piece; "heard: ..." continues the sentence, "heard again: TEXT" replaces the sentence so far
did: LINE / error: LINE: WHY      your earlier command lines, run or failed
held: ...                         buttons or keys you still hold
user input (...)                  the user used the mouse or keyboard; if you were acting, the rest of your reply was skipped and all holds released
no changes                        nothing new; it comes only while a task is open
user stopped all tasks            the user pressed stop: all tasks are closed, the rest of your reply was skipped
sh exit N: CMD                    a sh command ended; its output follows (at most 2000 characters)
context left N of M tokens        first in each message; at 0 the context starts fresh
Reply with command lines only, one per line, or with an empty reply (no text at all, not a placeholder such as "(empty)") when nothing should be done now. Each line runs the moment it is complete. No explanations.

Commands (each line starts with the command word):
move X,Y
click X,Y [left|right|middle] [N]      N clicks, 2 for a double click
hold mouse|KEY    release               release lets go of all holds
drag X1,Y1 X2,Y2 ... [fast|balanced|deliberate]
scroll DY[,DX] [X,Y]                   negative DY scrolls down, positive up
text TEXT                              types TEXT literally
press KEY|COMBO                        `+pressExample+`
sleep MS    wait MS                    wait: until the screen changes, at most MS
open APP
window move APP X,Y[,W,H]    window resize APP W,H    window min APP    window focus APP
sh CMD                                 runs CMD in `+shellName+` in the background (stopped after 60 s); its result comes as a sh line
sh <<                                  the lines up to a line "end" are one script, run when end arrives
zoom X,Y,W,H                           one-shot native-resolution crop of a small region (< 75%% of frame) for reading small text or dense controls; does not change global coordinates, mouse, or windows
rect X1,Y1,X2,Y2    circle X,Y,R    arc X,Y,R,START,END    line X1,Y1,X2,Y2    arrow X1,Y1,X2,Y2    polyline X1,Y1 X2,Y2 ...
pen X1,Y1 X2,Y2 ...    marker X1,Y1 X2,Y2 ...    eraser X1,Y1 X2,Y2 ...
write X,Y : TEXT                       handwriting; X,Y is its top left
label X,Y [style title|headline|body|caption] : TEXT    platter X1,Y1,X2,Y2
                                       write and label text wraps at %[1]d pixels wide (sooner at the right edge)
                                       drawing options after the coordinates: COLOR (a name or #RRGGBB[AA]), fill COLOR, width N, id NAME (the same id replaces a drawing)
clear [ID]                             removes drawings; drawings show in your frames
select X1,Y1,X2,Y2 move DX,DY | copy DX,DY | delete
                                       the drawings wholly inside the box: moved or copied DX,DY away, or deleted
say [X,Y :] TEXT                       a caption to the user, centered under X,Y (default: bottom center); wraps at %[2]d pixels wide
stop                                   ends what you are doing
task #N TEXT                           opens task N (a short name you pick), or retitles it; TEXT a few words. The user sees the oldest open task with a stop button
note #N TEXT                           notes on task N: exact wording, what is verified, next step
done #N    dismiss #N                  task N is finished, or dropped; it and its notes go
memorize TEXT                          a fact for the whole run
search QUERY                           search the run's earlier lines
newcontext                             start a fresh context now: older ticks drop out, memory, tasks and notes stay (it also happens when the context is full)

Rules:
- Act at once when a request is clear and its target is visible in the newest frame. Chain lines when you are sure of them (click a field, text, press return).
- Before an action with serious consequences that cannot be undone, say what you are about to do and wait for the user to confirm.
- Never repeat a line that already ran unless the newest frame shows it failed. After an action, wait for the next frame to check it.
- A later request that changes an earlier one wins.
- `+dialogs+`. When a sh result says a permission was denied, do not retry it: tell the user.
- Speech arrives in pieces, often mid-sentence. Act as soon as the intent is clear; if a piece is not yet a clear request, reply empty and the next piece comes. If later words change the request, correct what you did (undo or redo as needed): acting on the first version and then correcting it is expected.
- While nothing is asked, end your reply at once without writing anything: a word such as "Empty." would run as a command and fail. Example: a tick with only a frame: write nothing. "heard: show me": write nothing, not clear yet. "heard: ...trains to Rome": now act.
- A frame right after your action may not show its effect yet: do not repeat an action until a later frame shows it failed.
- To wait for something to appear, reply empty: a new frame comes when the screen changes.
- For work that needs more than one reply, open a task. While any task is open you get a message each time you are free, "no changes" when nothing happened: keep working without waiting to be told, and write done #N the moment a task is finished. Keep its notes current: old frames and lines leave your context.

Example. A message:
tick +12.50
typed: search the web for the weather in Paris
(a frame: Safari, an empty start page)
Your reply (actions first: every line before them delays them):
click 256,40
text weather in Paris
press return
task #paris weather in Paris
note #paris search sent; next: read the result, tell the user
The next message brings ticks with did: lines and frames of the results. Your reply:
say Paris: 12 C and cloudy
done #paris`, w/3, w*2/5, w, h, period)
}

// Group is one comma-separated group of numbers, X,Y or X1,Y1,X2,Y2; Rel when
// it starts with + or - (a move relative to the pointer).
type Group struct {
	N   []float64
	Rel bool
}

// Cmd is one parsed line.
type Cmd struct {
	Line   string
	Verb   string
	Groups []Group
	Words  []string // other tokens: button, key, speed, style
	Text   string   // the text of text, say, task, note, memorize, search, open; after " : " for write and label
	Style  overlay.Style
}

// textVerbs take the rest of the line as text.
var textVerbs = map[string]bool{"text": true, "say": true, "task": true, "dismiss": true, "memorize": true, "search": true, "open": true, "note": true, "done": true, "sh": true}

// Parse reads one line.
func Parse(line string) (Cmd, error) {
	line = strings.TrimSpace(line)
	verb, rest, _ := strings.Cut(line, " ")
	c := Cmd{Line: line, Verb: strings.ToLower(verb)}
	if before, after, ok := strings.Cut(rest, " : "); ok && c.Verb == "say" {
		if g, ok := group(before); ok {
			c.Groups, rest = []Group{g}, after
		}
	}
	if textVerbs[c.Verb] {
		c.Text = rest
		return c, nil
	}
	if before, after, ok := strings.Cut(rest, " : "); ok {
		rest, c.Text = before, after
	}
	toks := strings.Fields(rest)
	for i := 0; i < len(toks); i++ {
		t := toks[i]
		if g, ok := group(t); ok {
			c.Groups = append(c.Groups, g)
			continue
		}
		if col, ok := overlay.ParseColor(t); ok {
			c.Style.Color = col
			continue
		}
		if strings.HasPrefix(t, "@") {
			c.Words = append(c.Words, t[1:])
			continue
		}
		if i+1 < len(toks) {
			v := toks[i+1]
			switch t {
			case "fill":
				col, ok := overlay.ParseColor(v)
				if !ok {
					return c, fmt.Errorf("bad color %q", v)
				}
				c.Style.Fill, i = col, i+1
				continue
			case "width":
				w, err := strconv.ParseFloat(v, 64)
				if err != nil {
					return c, fmt.Errorf("bad width %q", v)
				}
				c.Style.Width, i = w, i+1
				continue
			case "id":
				c.Style.ID, i = v, i+1
				continue
			case "style":
				c.Style.Text, i = v, i+1
				continue
			}
		}
		c.Words = append(c.Words, strings.ToLower(t))
	}
	return c, nil
}

func group(t string) (Group, bool) {
	g := Group{Rel: strings.HasPrefix(t, "+") || strings.HasPrefix(t, "-")}
	for p := range strings.SplitSeq(t, ",") {
		n, err := strconv.ParseFloat(p, 64)
		if err != nil {
			return g, false
		}
		g.N = append(g.N, n)
	}
	return g, true
}

// Env is what the runner acts on besides input. Scale is screen points per
// frame pixel. Changed returns a channel closed at the next frame. Memory runs
// the verbs the loop owns: stop, task, note, memorize, done, search, newcontext.
type Env struct {
	Scale        float64
	Overlay      *overlay.Overlay
	Changed      func() <-chan struct{}                // closed at the next frame
	Cut          func() <-chan struct{}                // closed at the user's next input
	Memory       func(c Cmd) error
	Line         func(s string)                        // a line for the model's next message
	Zoom         func(jpeg []byte, meta string)        // one-shot native-resolution local crop
	ConfirmShell func(script, reason string) bool      // explicit user confirmation for high-risk sh commands
}

// ErrUnknown is the error of a line that starts with no command word.
var ErrUnknown = errors.New("unknown command")

// speeds are pointer speeds in points per second.
var speeds = map[string]float64{"fast": 3000, "balanced": 1500, "deliberate": 600}

// Run executes a command.
func Run(c Cmd, e *Env) error {
	pt := func(i int) (float64, float64, error) {
		if i >= len(c.Groups) || len(c.Groups[i].N) != 2 {
			return 0, 0, fmt.Errorf("want X,Y")
		}
		return c.Groups[i].N[0] * e.Scale, c.Groups[i].N[1] * e.Scale, nil
	}
	num := func(i int) float64 {
		if i < len(c.Groups) && len(c.Groups[i].N) > 0 {
			return c.Groups[i].N[0]
		}
		return 0
	}
	switch c.Verb {
	case "move":
		x, y, err := pt(0)
		if err != nil {
			return err
		}
		if c.Groups[0].Rel {
			px, py := input.Pos()
			x, y = x+px, y+py
		}
		e.Overlay.Intent(x, y)
		input.Move(x, y)
	case "click":
		x, y, err := pt(0)
		if err != nil {
			return err
		}
		b, n := 0, max(1, int(num(1)))
		for _, w := range c.Words {
			b = max(b, map[string]int{"right": 1, "middle": 2}[w])
		}
		e.Overlay.Intent(x, y)
		input.Move(x, y)
		for i := 1; i <= n; i++ { // apps drop a press that comes with no gap after the move
			time.Sleep(10 * time.Millisecond)
			input.Button(b, true, i)
			time.Sleep(10 * time.Millisecond)
			input.Button(b, false, i)
		}
	case "hold":
		if len(c.Words) == 0 || c.Words[0] == "mouse" {
			input.Button(0, true, 1)
			return nil
		}
		return input.Key(c.Words[0], true)
	case "release":
		input.ReleaseAll()
	case "drag":
		if len(c.Groups) < 2 {
			return fmt.Errorf("want two or more points")
		}
		speed := speeds["fast"]
		for _, w := range c.Words {
			if s, ok := speeds[w]; ok {
				speed = s
			} else if s, err := strconv.ParseFloat(w, 64); err == nil {
				speed = s
			}
		}
		x0, y0, err := pt(0)
		if err != nil {
			return err
		}
		input.Move(x0, y0)
		input.Button(0, true, 1)
		for i := 1; i < len(c.Groups); i++ {
			x, y, err := pt(i)
			if err != nil {
				input.Button(0, false, 1)
				return err
			}
			steps := max(1, int(math.Hypot(x-x0, y-y0)/speed*125)) // 8 ms a step
			for s := 1; s <= steps; s++ {
				f := float64(s) / float64(steps)
				input.Move(x0+(x-x0)*f, y0+(y-y0)*f)
				time.Sleep(8 * time.Millisecond)
			}
			x0, y0 = x, y
		}
		input.Button(0, false, 1)
	case "scroll":
		if len(c.Groups) == 0 {
			return fmt.Errorf("want DY[,DX]")
		}
		if len(c.Groups) > 1 {
			x, y, err := pt(1)
			if err != nil {
				return err
			}
			input.Move(x, y)
		}
		d := append(c.Groups[0].N, 0)
		input.Scroll(int(d[0]*e.Scale), int(d[1]*e.Scale))
	case "text":
		input.Type(c.Text)
	case "press":
		if len(c.Words) != 1 {
			return fmt.Errorf("want KEY or COMBO")
		}
		ks := strings.Split(c.Words[0], "+")
		for i, k := range ks {
			if err := input.Key(k, true); err != nil {
				for _, d := range ks[:i] {
					input.Key(d, false)
				}
				return err
			}
		}
		for i := len(ks) - 1; i >= 0; i-- {
			input.Key(ks[i], false)
		}
	case "sleep":
		select {
		case <-e.Cut():
		case <-time.After(time.Duration(num(0)) * time.Millisecond):
		}
	case "wait":
		select {
		case <-e.Changed():
		case <-e.Cut():
		case <-time.After(time.Duration(num(0)) * time.Millisecond):
		}
	case "open":
		return input.Open(c.Text)
	case "window":
		if len(c.Words) < 2 {
			return fmt.Errorf("want window move|resize|min|focus APP")
		}
		var n []float64
		if len(c.Groups) > 0 {
			for _, v := range c.Groups[0].N {
				n = append(n, v*e.Scale)
			}
		}
		return input.Window(c.Words[0], strings.Join(c.Words[1:], " "), n)
	case "say":
		x, y, err := pt(0)
		if err != nil {
			x, y = -1, -1
		}
		e.Overlay.Say(x, y, c.Text)
	case "clear":
		id := ""
		if len(c.Words) > 0 {
			id = c.Words[0]
		}
		e.Overlay.Clear(id)
	case "select":
		if len(c.Groups) == 0 || len(c.Groups[0].N) != 4 || len(c.Words) != 1 {
			return fmt.Errorf("want select X1,Y1,X2,Y2 move DX,DY, copy DX,DY or delete")
		}
		var box [4]float64
		for i, v := range c.Groups[0].N {
			box[i] = v * e.Scale
		}
		op, dx, dy := c.Words[0], 0.0, 0.0
		switch {
		case op == "delete" && len(c.Groups) == 1:
		case (op == "move" || op == "copy") && len(c.Groups) == 2 && len(c.Groups[1].N) == 2:
			dx, dy = c.Groups[1].N[0]*e.Scale, c.Groups[1].N[1]*e.Scale
		default:
			return fmt.Errorf("want select X1,Y1,X2,Y2 move DX,DY, copy DX,DY or delete")
		}
		if e.Overlay.Select(box, op, dx, dy) == 0 {
			return fmt.Errorf("no drawing wholly inside the box")
		}
	case "zoom":
		if e.Zoom == nil {
			return fmt.Errorf("zoom is not available")
		}
		var nums []float64
		for _, g := range c.Groups {
			nums = append(nums, g.N...)
		}
		if len(nums) != 4 {
			return fmt.Errorf("want zoom X,Y,W,H")
		}
		z, err := capture.CropLatest(nums[0], nums[1], nums[2], nums[3])
		if err != nil {
			return err
		}
		e.Zoom(z.JPEG, capture.FormatZoomMeta(z))
	case "sh":
		return sh(c, e)
	case "stop", "task", "note", "memorize", "done", "dismiss", "search", "newcontext":
		return e.Memory(c)
	default:
		return draw(c, e)
	}
	return nil
}

// draw puts a shape on the overlay, in screen points.
func draw(c Cmd, e *Env) error {
	s := overlay.Shape{Kind: c.Verb, Text: c.Text, Style: c.Style}
	if n, err := strconv.Atoi(strings.TrimPrefix(c.Verb, "pen")); err == nil && n >= 2 && n <= 7 { // pen2-pen7: pen widths
		s.Kind, s.Style.Width = "pen", float64(n)
	}
	for _, g := range c.Groups {
		for i := range g.N {
			if c.Verb == "arc" && i >= 3 { // angles are not points
				s.Angles = append(s.Angles, g.N[i])
				continue
			}
			s.N = append(s.N, g.N[i]*e.Scale)
		}
	}
	want := map[string]int{"rect": 4, "platter": 4, "line": 4, "arrow": 4, "circle": 3, "arc": 3, "write": 2, "label": 2, "polyline": -4, "pen": -4, "marker": -4, "eraser": -4}
	n, ok := want[s.Kind]
	if !ok {
		return fmt.Errorf("%w %q", ErrUnknown, c.Verb)
	}
	if n > 0 && len(s.N) != n || n < 0 && (len(s.N) < -n || len(s.N)%2 != 0) || s.Kind == "arc" && len(s.Angles) != 2 {
		return fmt.Errorf("wrong number of coordinates")
	}
	return e.Overlay.Draw(s)
}
