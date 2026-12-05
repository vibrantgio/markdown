package markdown

import (
	"math"

	"gioui.org/layout"
	"gioui.org/op"

	"github.com/vibrantgio/theme/tokens"
)

// Moving a document from outside its pointer events: a page in either
// direction, and the two ends.
//
// The moves take no layout.Context because a key arrives on the frame that
// handles it, before the document lays out again: each records what it was
// asked for and the next layout carries it out, which is also what bounds it
// at the document's ends.

// pageOverlapDivisor caps the overlap a page move keeps at this fraction of the
// viewport. On an ordinary reading column a line of text is far below the cap;
// it exists so a viewport only a line or two tall still advances by most of
// itself rather than barely moving.
const pageOverlapDivisor = 3

// recordLine stores one line of body text in pixels, which is the overlap a
// page move keeps. The factor is the ordinary ratio of a line's height to its
// text size — the exact shaped height varies by face and by line, and a page's
// overlap does not need to be exact, only to be about a line.
func (d *Document) recordLine(gtx layout.Context, style Style) {
	d.line = gtx.Sp(style.Text.Size) * 3 / 2
}

// keptPlace is the reader's place across a text size change: the block at
// the top of the viewport, and how far into that block the viewport's top
// edge is, as a share of the block's height. A zero share holds nothing.
type keptPlace struct {
	block int
	share float64
}

// keepPlace keeps the reader's place when the text size changes between two
// layouts. The block at the top of the viewport stays at the top. A block's
// height does not change in the text size's proportion, because its lines
// wrap again, so the offset into the block is kept as a share of its height
// and set again after the layout measures the block at the new text size;
// see [Document.restorePlace]. A viewport that shows the document's end
// keeps the end in view.
func (d *Document) keepPlace(s tokens.TextSize) {
	r := s.Ratio()
	changed := d.ratio != 0 && r != d.ratio
	d.ratio = r
	d.kept = keptPlace{}
	if !changed {
		return
	}
	p := d.list.Position()
	if !p.BeforeEnd {
		d.ScrollToEnd()
		return
	}
	if p.Offset <= 0 || p.First < 0 || p.First >= len(d.blocks) {
		return
	}
	h := d.find.heights[d.blocks[p.First]]
	if h <= 0 {
		return
	}
	d.kept = keptPlace{block: p.First, share: min(float64(p.Offset)/float64(h), 1)}
	d.list.ScrollPixels(-p.Offset)
}

// restorePlace sets the offset into the block [Document.keepPlace] kept at
// the top, now that the layout has measured the block at the new text size.
// The layout drew the block's top at the viewport's top, and the next frame
// draws the kept share of it above the viewport. A list that moved the block
// away from the top, at the document's end, keeps its own position.
func (d *Document) restorePlace(gtx layout.Context) {
	k := d.kept
	d.kept = keptPlace{}
	if k.share <= 0 || d.list.Position().First != k.block {
		return
	}
	h := d.find.heights[d.blocks[k.block]]
	if dy := int(math.Round(k.share * float64(h))); dy > 0 {
		d.list.ScrollPixels(dy)
		gtx.Execute(op.InvalidateCmd{})
	}
}

// Position returns the scroll position the document's most recent layout
// resolved: which block leads the viewport, how far into it the leading edge
// sits, how many blocks are laid out, and the estimated total height.
func (d *Document) Position() layout.Position { return d.list.Position() }

// PageDown moves the viewport one page toward the end of the document, and
// PageUp one page back. A page is the viewport less a line of overlap, so the
// line the reader was on stays on screen and the eye has somewhere to land.
//
// Both are bounded by the document: the last page stops at the end rather than
// scrolling content off it, and a document shorter than the viewport does not
// move at all. Before the document's first layout there is no viewport to
// measure a page against and neither moves anything.
func (d *Document) PageDown() { d.list.ScrollPixels(d.page()) }

// PageUp moves the viewport one page toward the start of the document. See
// [Document.PageDown].
func (d *Document) PageUp() { d.list.ScrollPixels(-d.page()) }

// ScrollToStart puts the document's first block at the top of the viewport.
func (d *Document) ScrollToStart() { d.list.ScrollToStart() }

// ScrollToEnd puts the document's last line at the bottom of the viewport, so
// the viewport shows the end of the text and no empty space past it.
func (d *Document) ScrollToEnd() { d.list.ScrollToEnd(len(d.blocks)) }

// ScrollToBlock puts the top-level block at index i at the top of the viewport.
// It is how an outline entry, or anything else naming a place in the document,
// takes the reader there: the same document keeps reading, seated somewhere
// else, so what the reader had open, scrolled and interacted with survives the
// move.
//
// The index is the one [Document.Blocks] is indexed by, which is also what
// [NewDocumentAt] seats a fresh document at. Out of range is not an error: a
// negative index goes to the start, and one past the last block goes as far as
// the document does.
func (d *Document) ScrollToBlock(i int) {
	if n := len(d.blocks); i >= n {
		d.ScrollToEnd()
		return
	}
	d.list.ScrollTo(i)
}

// page is the pixel distance one page move covers: the viewport the document
// last laid out in, less a line of overlap.
func (d *Document) page() int {
	v := d.list.Viewport()
	if v <= 0 {
		return 0
	}
	overlap := d.line
	if most := v / pageOverlapDivisor; overlap > most {
		overlap = most
	}
	if overlap < 0 {
		overlap = 0
	}
	return v - overlap
}

// ScrollToMatch brings the match at index i into view: a match already on
// screen stays where it is, and one off screen is seated near the middle of
// the viewport, which is where a reader stepping through matches looks.
//
// The index is [Document.Matches]'s, and one outside them moves nothing.
//
// Where a match lies is a result of the layout, and a list lays out only the
// rows in the viewport, so a match off screen has no rectangle to move to
// yet. The move then takes two frames — the first seats the match's block,
// the second places the match inside it — and the document asks for the
// second frame itself.
func (d *Document) ScrollToMatch(i int) {
	if i < 0 || i >= len(d.find.matches) {
		return
	}
	d.find.seek = i
	d.find.seated = false
}

// seekMatch carries out a pending [Document.ScrollToMatch] against what the
// last frame painted, before this frame's record of the marks replaces it.
// Every layout path that records marks calls it first.
func (d *Document) seekMatch(gtx layout.Context) {
	i := d.find.seek
	if i < 0 {
		return
	}
	if i >= len(d.find.matches) {
		d.find.seek = -1
		return
	}
	v := d.list.Viewport()
	if v <= 0 {
		// Before the first layout there is no viewport to place a match in;
		// this frame makes one and the next carries the move out.
		gtx.Execute(op.InvalidateCmd{})
		return
	}
	r := d.Matches()[i].Rect
	if r.Empty() {
		if d.find.seated {
			// The block was put at the top of the viewport and the match
			// still painted nothing: the block is where the reader is taken,
			// and there is nothing finer to move to.
			d.find.seek = -1
			return
		}
		d.find.seated = true
		d.ScrollToBlock(d.find.matches[i].Block)
		gtx.Execute(op.InvalidateCmd{})
		return
	}
	seated := d.find.seated
	d.find.seek = -1
	d.find.seated = false
	if !seated && r.Min.Y >= 0 && r.Max.Y <= v {
		// The reader is already looking at it.
		return
	}
	d.list.ScrollPixels(r.Min.Y - (v-r.Dy())/2)
}
