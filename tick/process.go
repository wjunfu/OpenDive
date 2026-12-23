package tick

import (
	"bytes"
	"image"
	"image/jpeg"
	"strings"
	"time"
	"unicode"
)

// ZoomFrame is a one-shot native-resolution local crop attached to a tick.
type ZoomFrame struct {
	JPEG []byte
	Meta string
}

// Processed is a tick as the model gets it: its lines and its frame, if any.
type Processed struct {
	N                int
	Start, End, Done time.Time
	Text             []string
	Asked            bool
	JPEGs            [][]byte
	Zooms            []ZoomFrame
	ref              *image.RGBA // the newest frame given to the model as of this tick
	heard            string      // the utterance as of this tick: the model has these words
	final            bool
}

// Empty is a tick with nothing for the model.
func (p *Processed) Empty() bool { return len(p.Text) == 0 && len(p.JPEGs) == 0 && len(p.Zooms) == 0 }

// process turns a tick into what the model gets; prev is the tick before it.
// This is the one knob that cuts what is sent. Today: frames at fps (the
// newest of each 1/fps of the tick), each unless it equals the last frame
// given beyond noise; the words heard since the last tick, incomplete as they are; and the
// tick's lines as they are.
func process(t Tick, prev *Processed) *Processed {
	p := &Processed{N: t.N, Start: t.Start, End: t.End, Text: t.Lines, Asked: t.Asked, Zooms: t.Zooms}
	if prev != nil {
		p.ref, p.heard, p.final = prev.ref, prev.heard, prev.final
	}
	for i, f := range t.Frames {
		if i+1 < len(t.Frames) && slot(t, t.Frames[i+1].At) == slot(t, f.At) {
			continue // a newer frame in the same slot
		}
		if f := f.Img; p.ref == nil || changed(p.ref, f) >= noise {
			var buf bytes.Buffer
			if err := jpeg.Encode(&buf, f, &jpeg.Options{Quality: 80}); err != nil {
				panic(err)
			}
			p.JPEGs, p.ref = append(p.JPEGs, buf.Bytes()), f
		}
	}
	for i, w := range t.Words { // a partial matters only as the newest of its utterance
		if !w.Final && i < len(t.Words)-1 {
			continue
		}
		had := p.heard
		if p.final {
			had = ""
		}
		if s := piece(had, w.Text); s != "" {
			p.Text = append(p.Text, s)
		}
		p.heard, p.final = w.Text, w.Final
	}
	return p
}

// fps is the frames a second process gives the model at most.
const fps = 4

// slot is the 1/fps part of the tick that time at falls in.
func slot(t Tick, at time.Time) int { return int(at.Sub(t.Start) * fps / time.Second) }

// piece is the line for the words of an utterance the model does not have:
// the words after the ones it has, or the whole utterance again if the
// recognizer changed words it already gave; "" when nothing is new.
func piece(had, text string) string {
	now, old := strings.Fields(text), strings.Fields(had)
	n := 0
	for n < len(old) && n < len(now) && norm(old[n]) == norm(now[n]) {
		n++
	}
	switch {
	case n == len(old) && n == len(now):
		return ""
	case n == len(old) && n > 0:
		return "heard: ..." + strings.Join(now[n:], " ")
	case n == len(old):
		return "heard: " + text
	}
	return "heard again: " + text
}

// norm is a word without case and punctuation.
func norm(w string) string {
	return strings.ToLower(strings.TrimFunc(w, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) }))
}

// noise is the pixels a frame must change to count: fewer is a caret blink.
const noise = 40

// changed counts the pixels whose color differs. The menu bar is left out
// (4% of the rows covers its last row too): its clock and status icons change
// on their own.
func changed(a, b *image.RGBA) int {
	n := 0
	for i := b.Stride * (b.Rect.Dy()*4/100 + 1); i < len(b.Pix); i += 4 {
		if a.Pix[i] != b.Pix[i] || a.Pix[i+1] != b.Pix[i+1] || a.Pix[i+2] != b.Pix[i+2] {
			n++
		}
	}
	return n
}
