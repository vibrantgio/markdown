package markdown

import (
	"fmt"
	"image"
	"image/color"
	"math"
	"strings"

	"gioui.org/f32"
	"gioui.org/font"
	"gioui.org/gesture"
	"gioui.org/io/event"
	"gioui.org/io/key"
	"gioui.org/io/pointer"
	"gioui.org/io/semantic"
	"gioui.org/layout"
	"gioui.org/op"
	"gioui.org/op/clip"
	"gioui.org/op/paint"
	"gioui.org/text"
	"gioui.org/unit"
	"gioui.org/widget"

	// fixed is part of Gio's text API surface (text.Parameters.PxPerEm and
	// text.Glyph metrics are fixed.Int26_6); it is already required by
	// gioui.org itself and introduces no new third-party dependency.
	"golang.org/x/image/math/fixed"

	"github.com/vibrantgio/components/list"
	"github.com/vibrantgio/components/paragraph"
	"github.com/vibrantgio/components/pointershape"
	"github.com/vibrantgio/components/scrollarea"
	"github.com/vibrantgio/components/scrollbar"
	"github.com/vibrantgio/theme/tokens"
	"github.com/vibrantgio/theme/typeset"
)

// Document lays out a parsed block tree. Allocate once per document instance
// with [NewDocument] and reuse on every frame: it holds the scroll position
// and the per-block interaction state (link focus/hover, task-box clicks,
// code block scroll) across frames.
//
// Top-level blocks are rows of a components/list, so only the blocks in the
// viewport are laid out: O(visible), not O(len(blocks)).
type Document struct {
	blocks []Block
	list   *list.State
	// text holds per-paragraph link state, keyed by the pointer
	// identity of the heading, paragraph, table cell, or image it backs.
	text map[any]*paragraph.State
	// code holds per-code-block horizontal scroll state.
	code map[*CodeBlock]*scrollarea.State
	// tables holds per-table horizontal scroll state, used when even the
	// min-content column widths overflow the constraint.
	tables map[*Table]*scrollarea.State
	// columns holds each table's measured column widths, and cells each
	// table cell's drawn call, so a table is shaped once per width, styling
	// and marking rather than three times a frame; see table.go.
	columns map[*Table]*tableMeasure
	cells   map[*TableCell]*cellRecord
	// images holds per-image-block provider results, so the provider and
	// texture upload run once per block, not per frame.
	images map[*Image]imageState
	// tasks holds per-task-item click and focus state, keyed by the
	// *[ListItem] Parse produced so a click reports that same pointer.
	tasks map[*ListItem]*taskState
	// place records where each top-level block sits among its siblings, which
	// is what spaces it; see [blockPlacement].
	place map[Block]blockPlacement
	// line is one line of body text in pixels, taken from the Style the last
	// layout was given. It is the overlap a page move keeps; see move.go.
	line int
	// ratio is the text size's ratio the last scrolling layout used, and zero
	// before the first. kept is the place a text size change holds until the
	// layout after it; see [Document.keepPlace].
	ratio float32
	kept  keptPlace
	// mark is the highlight this layout draws; see [Document.Highlight].
	mark blockMark
	// find is the query the document marks its matches of, and where the
	// last layout painted those marks; see find.go.
	find findState
	// word is the heading-word state: the command key, the word under the
	// pointer, and the marking a followed heading word left; see word.go.
	word wordState
	// hover is the address under the pointer and what the caller was last
	// told about it; see link.go.
	hover linkState
	// focus is the document's keyboard focus tag; see focus.go.
	focus focusTag
}

// blockMark is a highlight over one top-level block: the block's index and
// the fill it is marked with. The zero value marks nothing, and so does any
// index outside the document or any fill with no alpha in it.
type blockMark struct {
	block int
	fill  color.NRGBA
}

// imageState is a cached provider result: the [layout.Widget] serving a
// vector image, the uploaded raster texture, or a recorded failure that pins
// the alt-text fallback.
type imageState struct {
	widget layout.Widget
	src    paint.ImageOp
	ok     bool
}

// NewDocument returns a Document over blocks, scrolled to the top.
func NewDocument(blocks []Block) *Document {
	return &Document{
		blocks:  blocks,
		list:    list.NewState(),
		text:    make(map[any]*paragraph.State),
		code:    make(map[*CodeBlock]*scrollarea.State),
		tables:  make(map[*Table]*scrollarea.State),
		columns: make(map[*Table]*tableMeasure),
		cells:   make(map[*TableCell]*cellRecord),
		images:  make(map[*Image]imageState),
		tasks:   make(map[*ListItem]*taskState),
		place:   placements(blocks),
		mark:    blockMark{block: -1},
		find: findState{
			current: -1,
			seek:    -1,
			rows:    make(map[Block][2]int),
			heights: make(map[Block]int),
		},
		word: wordState{
			block: -1,
			cands: make(map[any][]wordRange),
		},
	}
}

// NewDocumentAt returns a Document whose initial first-visible block index is
// first. Intended for golden-image testing; production code uses NewDocument
// and lets pointer events drive scrolling.
func NewDocumentAt(blocks []Block, first int) *Document {
	d := NewDocument(blocks)
	d.list = list.NewStateAt(first)
	return d
}

// Blocks returns the document's top-level blocks.
func (d *Document) Blocks() []Block { return d.blocks }

// Highlight marks the top-level block at index block with the given fill: a
// field painted under that block's content, sized to the block's own laid-out
// box rather than to the column it is read in, so what is marked is the
// content and not the row it occupies. block indexes d.Blocks, as
// [Document.ScrollToBlock]'s does.
//
// The marking is frame state and not document state: the caller owns its
// lifetime and its going, handing a fill whose alpha it has scaled, and sets
// it before every [Document.Layout]. An index outside the document, or a
// fill with no alpha in it, marks nothing.
//
// It marks where the reader was brought, which is not what [Document.Find]
// marks; see the package documentation.
func (d *Document) Highlight(block int, fill color.NRGBA) {
	d.mark = blockMark{block: block, fill: fill}
}

// ClearHighlight unmarks whatever [Document.Highlight] marked.
func (d *Document) ClearHighlight() { d.mark = blockMark{block: -1} }

// marked returns the block the highlight is on, nil when nothing is marked.
// It resolves to a block value rather than an index because the layout paths
// see one block at a time and know it by identity, not by position.
func (d *Document) marked() Block {
	if d.mark.fill.A == 0 || d.mark.block < 0 || d.mark.block >= len(d.blocks) {
		return nil
	}
	return d.blocks[d.mark.block]
}

// markedBlock lays b out and, when b carries a marking, paints the fill under
// the content at exactly the size b laid out to. There are two markings and
// they compose: the caller's, set through [Document.Highlight], and the one a
// followed heading word left on the heading it went to.
func (d *Document) markedBlock(gtx layout.Context, shaper *text.Shaper, style Style, b, marked, arrived Block) layout.Dimensions {
	if b != marked && b != arrived {
		return d.block(gtx, shaper, style, b)
	}
	// The text stands on the fills painted under it, the caller's below the
	// arrival's, so each fill is told to it in the order it is painted.
	bgtx := gtx
	if b == marked {
		bgtx = typeset.WithFill(bgtx, d.mark.fill)
	}
	if b == arrived {
		bgtx = typeset.WithFill(bgtx, d.arrivalFill(style))
	}
	macro := op.Record(gtx.Ops)
	dims := d.block(bgtx, shaper, style, b)
	drawn := macro.Stop()
	box := clip.Rect{Max: dims.Size}.Op()
	if b == marked {
		paint.FillShape(gtx.Ops, d.mark.fill, box)
	}
	if b == arrived {
		paint.FillShape(gtx.Ops, d.arrivalFill(style), box)
	}
	drawn.Add(gtx.Ops)
	return dims
}

// LayoutColumn lays out every block in a natural-height vertical column with
// no internal scrolling: the document takes exactly the height its content
// needs. Intended for embedding a document inside a context that scrolls
// already — a chat message row, a card — where [Layout]'s own viewport would
// fight the outer one. It is O(len(blocks)) per frame, so it suits the short
// documents such contexts hold.
//
// [Style.EndSpace] is not spent here: the space below an embedded document's
// end belongs to whoever is scrolling it.
func (d *Document) LayoutColumn(gtx layout.Context, shaper *text.Shaper, style Style) layout.Dimensions {
	style = style.sized()
	d.wordFrame(gtx)
	d.hoverFrame()
	d.findFrame(false)
	dims := d.column(gtx, shaper, style, d.blocks)
	d.hoverReport(gtx, style)
	return dims
}

// Layout lays out the document's visible blocks in a vertical scrolling list.
//
// The shaper is the application's, typically the theme typography's cached
// [tokens.Typography.Shaper]; see the package documentation for what its
// collection must hold for Style.Mono to resolve.
func (d *Document) Layout(gtx layout.Context, shaper *text.Shaper, style Style) layout.Dimensions {
	style = style.sized()
	d.keepPlace(style.TextSize)
	d.recordLine(gtx, style)
	d.wordFrame(gtx)
	d.hoverFrame()
	d.seekMatch(gtx)
	d.findFrame(true)
	d.focusArea(gtx)
	dims := list.Layout(gtx, d.list, d.blocks, d.row(shaper, style, style.StartSpace, style.EndSpace))
	d.restorePlace(gtx)
	d.hoverReport(gtx, style)
	return dims
}

// LayoutScrollbar lays out the document exactly like [Layout] and additionally
// draws bar along its trailing edge, reporting where the viewport sits on the
// document and how much of it is showing. It draws nothing when the whole
// document fits, and dragging it scrolls the document.
//
// anchor decides whether the bar reserves a lane beside the prose
// ([list.Occupy]) or floats over it ([list.Overlay]). A reading column wants
// Occupy: the lane costs a few dp of measure once, where an overlay bar
// lands on the ends of the lines it is drawn over.
//
// The bar is the design system's — build it with [scrollbar.FromTokens] from
// the same colour tokens the [Style] came from — so a document's scrollbar is
// the same object as a list's. A document laid out with [Layout] has no
// scrollbar at all, which is what an embedder inside its own scrolling
// viewport wants.
func (d *Document) LayoutScrollbar(gtx layout.Context, shaper *text.Shaper, style Style, bar scrollbar.Style, anchor list.Anchor) layout.Dimensions {
	style = style.sized()
	d.keepPlace(style.TextSize)
	d.recordLine(gtx, style)
	d.wordFrame(gtx)
	d.hoverFrame()
	d.seekMatch(gtx)
	d.findFrame(true)
	d.focusArea(gtx)
	dims := list.LayoutScrollbar(gtx, d.list, bar, anchor, d.blocks, d.row(shaper, style, style.StartSpace, style.EndSpace))
	d.restorePlace(gtx)
	d.hoverReport(gtx, style)
	return dims
}

// row returns the per-block row function both list entry points lay out. start
// is added above the document's first block and end below its last, each at
// that one place and nowhere else, which is what makes them resting positions
// rather than margins every frame pays for; see [Style.StartSpace] and
// [Style.EndSpace]. They ride in the row itself so the list measures them as
// content: the scroll bounds, the page moves and the scrollbar's geometry then
// all agree about where the document begins and ends without being told.
//
// A document of one block takes both, being its own first and last.
func (d *Document) row(shaper *text.Shaper, style Style, start, end unit.Dp) func(layout.Context, Block) layout.Dimensions {
	marked, arrived := d.marked(), d.arrived()
	var first, last Block
	if n := len(d.blocks); n > 0 {
		if start > 0 {
			first = d.blocks[0]
		}
		if end > 0 {
			last = d.blocks[n-1]
		}
	}
	return func(gtx layout.Context, b Block) layout.Dimensions {
		top, bottom := blockSpace(style, b, d.placeOf(b))
		if b == first {
			top += start
		}
		if b == last {
			bottom += end
		}
		from := len(d.find.found)
		seq := d.hover.seq
		dims := layout.Inset{Top: top, Bottom: bottom}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
			defer d.linkInto(image.Pt(0, gtx.Dp(top)))()
			return d.measured(gtx, style, func(gtx layout.Context) layout.Dimensions {
				gtx.Constraints.Min = image.Point{}
				return d.markedBlock(gtx, shaper, style, b, marked, arrived)
			})
		})
		if d.hover.seq != seq {
			// The box came out of this row, and the list is what decides
			// where the row sits; see [Document.LinkBox].
			d.hover.row = b
		}
		if d.find.active() {
			d.shift(from, image.Pt(0, gtx.Dp(top)))
		}
		d.recordRow(b, from, dims.Size.Y)
		return dims
	}
}

// measured lays one top-level block out between the horizontal insets
// [Style.BlockInsets] gives it, and reports the width it was given back
// including them, the way [layout.Inset] reports its own. It is the horizontal
// half of the row's inset, spent here in pixels rather than in Dp because the
// two margins that centre a block are a division of what is there and not
// authored space.
func (d *Document) measured(gtx layout.Context, style Style, w layout.Widget) layout.Dimensions {
	lead, trail := style.BlockInsets(gtx, gtx.Constraints.Max.X)
	cgtx := gtx
	cgtx.Constraints.Max.X = max(gtx.Constraints.Max.X-lead-trail, 0)
	cgtx.Constraints.Min.X = min(gtx.Constraints.Min.X, cgtx.Constraints.Max.X)
	if lead > 0 {
		defer op.Offset(image.Pt(lead, 0)).Push(gtx.Ops).Pop()
	}
	from := len(d.find.found)
	leave := d.linkInto(image.Pt(lead, 0))
	dims := w(cgtx)
	leave()
	d.shift(from, image.Pt(lead, 0))
	return layout.Dimensions{
		Size:     image.Pt(dims.Size.X+lead+trail, dims.Size.Y),
		Baseline: dims.Baseline,
	}
}

// BlockInsets returns the leading and trailing insets, in pixels, a top-level
// block of a document laid out by [Document.Layout] or
// [Document.LayoutScrollbar] is placed between in a viewport width pixels
// wide. With [list.Occupy] the width is the viewport less the bar's lane,
// which the list takes off before the document is laid out. A composition
// that draws rows of its own beside the document's blocks calls this to place
// them on the same edges.
//
// The padding, [Style.Gutter], is kept on both sides of a measured block at
// every width, and the measure is capped at the width less both paddings. A
// width with room for the measure and both paddings centres the measure in
// it; a narrower width gives the block what is left once both paddings are
// kept, so the text never runs against either edge and no minimum width is
// needed.
//
// With no measure the block takes the width less the trailing padding, which
// is the strip a scrollbar is placed in at the viewport's own edge.
func (s Style) BlockInsets(gtx layout.Context, width int) (lead, trail int) {
	s = s.sized()
	pad := gtx.Dp(s.Gutter)
	m := gtx.Dp(s.Measure)
	if m <= 0 {
		return 0, pad
	}
	if m < width-2*pad {
		lead = (width - m) / 2
		return lead, width - m - lead
	}
	trail = min(pad, max(width, 0))
	return min(pad, max(width-trail, 0)), trail
}

// blockPlacement is where a block sits among its siblings, which is what damps
// the space around it. A heading opening the run has nothing above to separate
// itself from; two headings in a row are one announcement rather than two
// sections, so the pair closes up from both sides — the shaped lines alone
// leave a heading's descent and the next heading's ascent between them, which
// is already as much blank as a section break carries. A paragraph with a list
// directly under it is announcing that list, and closes up towards it.
//
// The zero value is the ordinary block, spaced by the block gap alone.
type blockPlacement struct {
	// first marks the block that opens the run.
	first bool
	// under marks a heading directly below another heading.
	under bool
	// over marks a heading directly above another heading.
	over bool
	// announcing marks a paragraph directly above a list.
	announcing bool
}

// placements records where every block among blocks sits, keeping only the ones
// with somewhere to be. A document's blocks are fixed for its life, so this is
// computed once at construction: the row function sees one block at a time and
// cannot tell what surrounds it.
func placements(blocks []Block) map[Block]blockPlacement {
	m := make(map[Block]blockPlacement)
	for i, b := range blocks {
		if p := placement(blocks, i); p != (blockPlacement{}) {
			m[b] = p
		}
	}
	return m
}

// placement classifies the block at index i of blocks.
func placement(blocks []Block, i int) blockPlacement {
	p := blockPlacement{first: i == 0}
	if i > 0 {
		_, p.under = blocks[i-1].(*Heading)
	}
	if i < len(blocks)-1 {
		_, p.over = blocks[i+1].(*Heading)
		if _, ok := blocks[i].(*Paragraph); ok {
			_, p.announcing = blocks[i+1].(*List)
		}
	}
	return p
}

// placeOf returns the recorded placement of a top-level block; the zero value
// for the blocks that have no placement worth recording.
func (d *Document) placeOf(b Block) blockPlacement {
	return d.place[b]
}

// blockSpace returns the vertical space a block puts above and below itself.
// An ordinary block closes with BlockGap and reaches nothing above it, so the
// space between two of them is one gap. A heading closes with its own,
// tighter space instead, and reaches above the gap by however much its space
// above exceeds one — opening none at all where it is the run's first block
// or sits directly under another heading, and closing with half its space
// where the next block is a heading. A paragraph announcing the list under it
// closes with the seam instead of the gap.
//
// The seam is spent by the paragraph rather than claimed by the list, which is
// what keeps it a plain space: the block above has not closed yet when the
// decision is made, where a list claiming the seam would have to claim a
// negative one against a gap already spent.
func blockSpace(style Style, b Block, p blockPlacement) (top, bottom unit.Dp) {
	h, ok := b.(*Heading)
	if !ok {
		if p.announcing {
			return 0, style.listSpace()
		}
		return 0, style.BlockGap
	}
	above, below := style.headingSpace(h.Level)
	top = above - style.BlockGap
	if p.first || p.under {
		top = 0
	}
	if p.over {
		below /= 2
	}
	return top, below
}

// block dispatches one block to the code that lays it out.
func (d *Document) block(gtx layout.Context, shaper *text.Shaper, style Style, b Block) layout.Dimensions {
	switch b := b.(type) {
	case *Heading:
		h := style.heading(b.Level)
		return d.prose(gtx, shaper, style, h, b, b.Spans, style.spanStyles(b.Spans, font.Bold))
	case *Paragraph:
		return d.prose(gtx, shaper, style, style.Text, b, b.Spans, style.spanStyles(b.Spans, font.Normal))
	case *List:
		return d.listBlock(gtx, shaper, style, b)
	case *Blockquote:
		return d.blockquote(gtx, shaper, style, b)
	case *CodeBlock:
		return d.codeBlock(gtx, shaper, style, b)
	case *Rule:
		return rule(gtx, style)
	case *Table:
		return d.table(gtx, shaper, style, b)
	case *Image:
		return d.image(gtx, shaper, style, b)
	}
	return layout.Dimensions{}
}

// column stacks blocks vertically, spacing each pair the way the list rows
// are spaced — the ordinary gap between ordinary blocks, a heading's own
// asymmetric space around a heading — and returns the union size. Nothing is
// added above the first block or below the last: an embedded column takes
// exactly its content's height.
func (d *Document) column(gtx layout.Context, shaper *text.Shaper, style Style, blocks []Block) layout.Dimensions {
	cgtx := gtx
	cgtx.Constraints.Min = image.Point{}
	marked, arrived := d.marked(), d.arrived()
	var size image.Point
	closing := 0 // the space the previous block closes with
	for i, b := range blocks {
		top, bottom := blockSpace(style, b, placement(blocks, i))
		if i > 0 {
			size.Y += closing + gtx.Dp(top)
		}
		from := len(d.find.found)
		leave := d.linkInto(image.Pt(0, size.Y))
		tr := op.Offset(image.Pt(0, size.Y)).Push(gtx.Ops)
		dims := d.markedBlock(cgtx, shaper, style, b, marked, arrived)
		tr.Pop()
		leave()
		d.shift(from, image.Pt(0, size.Y))
		size.Y += dims.Size.Y
		size.X = max(size.X, dims.Size.X)
		closing = gtx.Dp(bottom)
	}
	return layout.Dimensions{Size: size}
}

// textState returns the persistent paragraph state for a heading, paragraph,
// table cell, or image fallback, keyed by pointer identity.
func (d *Document) textState(b any) *paragraph.State {
	s, ok := d.text[b]
	if !ok {
		s = paragraph.NewState()
		d.text[b] = s
	}
	return s
}

// codeState returns the persistent sideways scroll state for a code block.
func (d *Document) codeState(b *CodeBlock) *scrollarea.State {
	s, ok := d.code[b]
	if !ok {
		s = scrollarea.NewState()
		d.code[b] = s
	}
	return s
}

// tableState returns the persistent sideways scroll state for a table.
func (d *Document) tableState(b *Table) *scrollarea.State {
	s, ok := d.tables[b]
	if !ok {
		s = scrollarea.NewState()
		d.tables[b] = s
	}
	return s
}

// quoteBarWidth is the width of the bar leading a blockquote.
const quoteBarWidth = unit.Dp(3)

// codeEdge is how wide the hairline around a fence is drawn when
// [Style].CodeBorder asks for one. It is the width every other line in a
// document is drawn at — a thematic break, a table's rules — because an edge
// that has to be seen is not the same thing as an edge that has to be
// noticed: the block is already a block, and the line only has to say where
// it ends.
const codeEdge = unit.Dp(1)

// blockquote renders a quoted group as an inset column with a leading
// token-coloured bar spanning the content height. Text inside the quote uses
// the muted QuoteColor; nested quotes recurse.
func (d *Document) blockquote(gtx layout.Context, shaper *text.Shaper, style Style, q *Blockquote) layout.Dimensions {
	qs := style
	qs.Text.Color = style.QuoteColor
	inset := gtx.Dp(style.space(unit.Dp(tokens.Spacing.S3)))

	cgtx := gtx
	cgtx.Constraints.Min = image.Point{}
	cgtx.Constraints.Max.X -= inset
	from := len(d.find.found)
	leave := d.linkInto(image.Pt(inset, 0))
	macro := op.Record(gtx.Ops)
	content := d.column(cgtx, shaper, qs, q.Blocks)
	call := macro.Stop()
	leave()
	d.shift(from, image.Pt(inset, 0))

	paint.FillShape(gtx.Ops, style.QuoteBar, clip.Rect{
		Max: image.Pt(gtx.Dp(quoteBarWidth), content.Size.Y),
	}.Op())
	tr := op.Offset(image.Pt(inset, 0)).Push(gtx.Ops)
	call.Add(gtx.Ops)
	tr.Pop()

	return layout.Dimensions{Size: image.Pt(inset+content.Size.X, content.Size.Y)}
}

// codeBlock renders monospace code on a rounded surface-coloured background
// spanning the full width, with tabs already expanded at parse time.
//
// A code block's own line breaks are the code, so a line too wide for the
// column is never reflowed and never cut away: the block is a horizontal
// scroll area (components/scrollarea), and the part that does not fit is
// scrolled to. The area fills the block's box inside its rim. The fence's
// padding is inside the area on all four sides and moves with the code, as a
// platform text view's inset moves with the text. The first glyph reaches the
// rim once the block is scrolled, and the code is clipped at the rim. A block
// that fits lays out exactly as it would with no scroll area at all: same
// height, same clip, no bar.
//
// The block is the region that scrolls, so the area draws the bar of an
// overflowing block at its own bottom edge, across the box inside the rim. A
// bar that stands (list.AnchorFor answers Occupy) takes a lane of its own
// there: the block grows by the bar's width and the code with its padding
// stops short of the lane. A bar that fades takes no lane and is drawn over
// the bottom padding.
//
// A Style.CodeBorder with any alpha in it edges the fence: the border colour
// fills the block's whole rounded box and the block's own fill covers a box
// one hairline smaller, concentric with it, so the rim is drawn without a
// stroke and without a seam. The area fills that inner box, and the padding
// inside the area is one hairline smaller, so the code sits where it sits in
// an unedged fence. The block's own size is the outer box either way, so
// edging one moves nothing below it.
func (d *Document) codeBlock(gtx layout.Context, shaper *text.Shaper, style Style, cb *CodeBlock) layout.Dimensions {
	pad := gtx.Dp(style.space(unit.Dp(tokens.Spacing.S3)))
	radius := gtx.Dp(unit.Dp(tokens.Radius.Base))
	codeStyle := paragraph.Style{Color: style.CodeColor, Size: style.CodeSize}
	spans := style.codeSpans(cb)
	area := scrollarea.Style{}

	edge := 0
	if style.CodeBorder.A > 0 {
		edge = max(gtx.Dp(codeEdge), 1)
	}
	// The padding inside the area, which starts one rim inside the box.
	in := max(pad-edge, 0)

	spans, key := d.fills(style, cb, spans)
	codeStyle = d.filled(codeStyle, key)
	code := func(gtx layout.Context) layout.Dimensions {
		gtx.Constraints.Min = image.Point{}
		gtx.Constraints.Max.X = max(gtx.Constraints.Max.X-2*in, 0)
		gtx.Constraints.Max.Y = max(gtx.Constraints.Max.Y-2*in, 0)
		tr := op.Offset(image.Pt(in, in)).Push(gtx.Ops)
		dims := paragraph.Render(shaper, codeStyle, spans, paragraph.Idle())(gtx)
		tr.Pop()
		return layout.Dimensions{Size: dims.Size.Add(image.Pt(2*in, 2*in)), Baseline: dims.Baseline + in}
	}
	cgtx := typeset.WithFill(gtx, style.CodeBackground)
	cgtx.Constraints.Min = image.Point{}
	cgtx.Constraints.Max.X = max(gtx.Constraints.Max.X-2*edge, 0)
	// The vertical padding is drawn inside the area but is not part of the
	// height the code has to fit in: a fence takes its content's height and
	// pads it, rather than making the content fit a viewport two paddings
	// shorter.
	cgtx.Constraints.Max.Y += 2 * in
	state := d.codeState(cb)
	bar := style.CodeScrollbar
	from := len(d.find.found)
	leave := d.linkInto(image.Pt(pad, pad))
	macro := op.Record(gtx.Ops)
	tr := op.Offset(image.Pt(edge, edge)).Push(gtx.Ops)
	var content layout.Dimensions
	if bar.Width() > 0 {
		content = area.LayoutScrollbar(cgtx, state, bar, code)
	} else {
		content = area.Layout(cgtx, state, code)
	}
	tr.Pop()
	call := macro.Stop()
	leave()
	// The padding the code is drawn inside, both axes. What the scroll area
	// has moved sideways is not in it: a mark in a fence scrolled off the
	// viewport is reported where it sits in the code.
	d.shift(from, image.Pt(pad, pad))

	total := image.Pt(gtx.Constraints.Max.X, content.Size.Y+2*edge)
	box := image.Rectangle{Max: total}
	fence := clip.UniformRRect(box, radius)
	if edge > 0 {
		paint.FillShape(gtx.Ops, style.CodeBorder, fence.Op(gtx.Ops))
		fence = clip.UniformRRect(box.Inset(edge), max(radius-edge, 0))
	}
	paint.FillShape(gtx.Ops, style.CodeBackground, fence.Op(gtx.Ops))
	if state.Overflows() {
		// The code reaches the rim once scrolled, so an overflowing fence
		// clips it to the rounded box inside the rim. A fence that fits
		// reaches no corner, and clipping it would cost the corners'
		// anti-aliasing a pixel for nothing.
		defer fence.Push(gtx.Ops).Pop()
	}
	call.Add(gtx.Ops)

	return layout.Dimensions{Size: total}
}

// rule renders a thematic break: a full-width 1 dp line, and nothing else. It
// adds no space of its own — the reading rhythm is wide enough to say "section
// break", and doubling it around the line only opens a hole, so the break is a
// block spaced like every other block.
func rule(gtx layout.Context, style Style) layout.Dimensions {
	w := gtx.Constraints.Max.X
	th := max(gtx.Dp(1), 1)
	paint.FillShape(gtx.Ops, style.RuleColor, clip.Rect{Max: image.Pt(w, th)}.Op())
	return layout.Dimensions{Size: image.Pt(w, th)}
}

// cellSpans returns a table cell's paragraph spans; header cells are
// emphasised with the bold run weight.
func cellSpans(style Style, cell *TableCell, header bool) []paragraph.SpanStyle {
	w := font.Normal
	if header {
		w = font.Bold
	}
	return style.spanStyles(cell.Spans, w)
}

// table renders a GFM table as a grid: the emphasised header row on the
// TableHeaderBackground surface above the body rows, ruled by 1 dp
// TableBorder lines. Each column takes its widest cell's natural width;
// when the grid would overflow the constraint, columns shrink towards —
// but never below — their min-content width (the widest single word), the
// deficit removed from the columns' slack in proportion, so prose columns
// wrap while narrow columns keep their longest word intact. When even the
// min-content widths overflow, the grid scrolls sideways like a code
// block. Cell content honours the column alignment.
//
// A table that scrolls is a scroll area, and a scroll area has its bar at its
// own bottom edge. The table draws [Style].TableScrollbar there through
// components/scrollarea, across the table's full width. A bar that stands
// (list.AnchorFor answers Occupy) has a lane of its own below the grid, so
// the table is taller by the bar's width. A bar that fades takes no lane. The
// grid is clipped at its cut edge. A table that fits draws no bar and takes
// no lane.
//
// The column widths and the cells' drawing are kept between frames rather
// than measured again on each; see table.go.
func (d *Document) table(gtx layout.Context, shaper *text.Shaper, style Style, t *Table) layout.Dimensions {
	cols := len(t.Header)
	if cols == 0 || cols != len(t.Alignments) {
		return layout.Dimensions{}
	}
	rows := make([][]*TableCell, 0, len(t.Rows)+1)
	rows = append(rows, t.Header)
	rows = append(rows, t.Rows...)

	border := max(gtx.Dp(1), 1)
	pad := gtx.Dp(style.space(unit.Dp(tokens.Spacing.S2)))
	avail := max(gtx.Constraints.Max.X-(cols+1)*border-cols*2*pad, 0)

	skey := cellStyleOf(gtx, shaper, style)
	widths := d.columnWidths(gtx, shaper, style, skey, t, rows, cols, avail)
	total := 0
	for _, w := range widths {
		total += w
	}
	tableW := total + (cols+1)*border + cols*2*pad

	if tableW <= gtx.Constraints.Max.X {
		return d.tableGrid(gtx, shaper, style, skey, t, rows, widths)
	}
	// Even the min-content widths overflow: the grid scrolls sideways,
	// clipped to the column.
	grid := func(gtx layout.Context) layout.Dimensions {
		return d.tableGrid(gtx, shaper, style, skey, t, rows, widths)
	}
	area := scrollarea.Style{}
	if style.TableScrollbar.Width() <= 0 {
		return area.Layout(gtx, d.tableState(t), grid)
	}
	return area.LayoutScrollbar(gtx, d.tableState(t), style.TableScrollbar, grid)
}

// columnWidths returns the widths the table's columns are laid out at,
// measuring them only when the styling or the available content width has
// changed since the last frame that measured. The two measuring passes are
// the table's whole shaping spent twice over, and neither depends on
// anything else about the frame.
func (d *Document) columnWidths(gtx layout.Context, shaper *text.Shaper, style Style, skey cellStyle, t *Table, rows [][]*TableCell, cols, avail int) []int {
	m := d.tableMeasured(t)
	if m.style != skey || len(m.naturals) != cols {
		*m = tableMeasure{style: skey}
	}
	if m.measured && m.avail == avail {
		return m.widths
	}
	m.naturals = naturalColumnWidths(gtx, shaper, style, rows, cols, avail)
	total := 0
	for _, w := range m.naturals {
		total += w
	}
	m.widths = m.naturals
	if total > avail {
		if m.mins == nil {
			m.mins = minColumnWidths(gtx, shaper, style, rows, cols)
		}
		// A column never shrinks below its longest word, and never grows
		// past its natural width on account of one.
		mins := make([]int, cols)
		for i := range mins {
			mins[i] = min(m.mins[i], m.naturals[i])
		}
		m.widths = distributeWidths(m.naturals, mins, avail)
	}
	m.avail, m.measured = avail, true
	return m.widths
}

// naturalColumnWidths measures each column at the full content width: record
// each cell, discard the ops, and keep the widest natural width per column.
func naturalColumnWidths(gtx layout.Context, shaper *text.Shaper, style Style, rows [][]*TableCell, cols, avail int) []int {
	naturals := make([]int, cols)
	mgtx := gtx
	mgtx.Constraints.Min = image.Point{}
	mgtx.Constraints.Max.X = avail
	for ri, row := range rows {
		for ci, cell := range row {
			if ci >= cols {
				break
			}
			m := op.Record(gtx.Ops)
			dims := paragraph.Render(shaper, style.Text, cellSpans(style, cell, ri == 0), paragraph.Idle())(mgtx)
			m.Stop()
			naturals[ci] = max(naturals[ci], dims.Size.X)
		}
	}
	return naturals
}

// minColumnWidths measures each column's min-content width: the widest
// single whitespace-separated word across its cells, in the cell's span
// styling. Only called when the natural widths overflow, so the fitting
// fast path pays nothing for it. The widths are unclamped — a column no
// wider than its longest word is clamped by the caller, which holds the
// natural widths the clamp is against.
func minColumnWidths(gtx layout.Context, shaper *text.Shaper, style Style, rows [][]*TableCell, cols int) []int {
	mgtx := gtx
	mgtx.Constraints.Min = image.Point{}
	mgtx.Constraints.Max = image.Pt(1e6, 1e6)
	mins := make([]int, cols)
	for ri, row := range rows {
		for ci, cell := range row {
			if ci >= cols {
				break
			}
			for _, sp := range cellSpans(style, cell, ri == 0) {
				for _, word := range strings.Fields(sp.Content) {
					w := sp
					w.Content = word
					m := op.Record(gtx.Ops)
					dims := paragraph.Render(shaper, style.Text, []paragraph.SpanStyle{w}, paragraph.Idle())(mgtx)
					m.Stop()
					mins[ci] = max(mins[ci], dims.Size.X)
				}
			}
		}
	}
	return mins
}

// distributeWidths sizes columns for avail total content width: natural
// widths when they fit, otherwise each column shrunk towards — but never
// below — its min-content width, the deficit removed from the columns'
// slack (natural − min) in proportion. When even the minima overflow every
// column gets its minimum and the caller lets the grid overflow.
func distributeWidths(naturals, mins []int, avail int) []int {
	total, totalMin := 0, 0
	for i := range naturals {
		total += naturals[i]
		totalMin += mins[i]
	}
	widths := make([]int, len(naturals))
	switch {
	case total <= avail:
		copy(widths, naturals)
	case totalMin >= avail:
		copy(widths, mins)
	default:
		slack := total - totalMin
		extra := avail - totalMin
		rem := avail
		for i := range widths {
			widths[i] = mins[i] + (naturals[i]-mins[i])*extra/slack
			rem -= widths[i]
		}
		// Integer division under-fills; hand the remainder to columns that
		// still have slack.
		for rem > 0 {
			grown := false
			for i := range widths {
				if rem > 0 && widths[i] < naturals[i] {
					widths[i]++
					rem--
					grown = true
				}
			}
			if !grown {
				break
			}
		}
	}
	return widths
}

// tableGrid lays out the grid at the given column widths.
func (d *Document) tableGrid(gtx layout.Context, shaper *text.Shaper, style Style, skey cellStyle, t *Table, rows [][]*TableCell, widths []int) layout.Dimensions {
	cols := len(widths)
	border := max(gtx.Dp(1), 1)
	pad := gtx.Dp(style.space(unit.Dp(tokens.Spacing.S2)))
	total := 0
	for _, w := range widths {
		total += w
	}
	tableW := total + (cols+1)*border + cols*2*pad

	// Rows top to bottom, one horizontal rule above each and one below the
	// last; vertical rules span the finished height at the end.
	y := 0
	hline := func() {
		paint.FillShape(gtx.Ops, style.TableBorder, clip.Rect{
			Min: image.Pt(0, y),
			Max: image.Pt(tableW, y+border),
		}.Op())
		y += border
	}
	calls := make([]op.CallOp, cols)
	sizes := make([]image.Point, cols)
	// The marks a cell paints are recorded in the cell's own coordinates and
	// carried out to the grid's when the cell is placed, which is the first
	// moment its alignment within the column is known.
	marks := make([][2]int, cols)
	for ri, row := range rows {
		hline()
		rowH := 0
		cgtx := gtx
		if ri == 0 {
			cgtx = typeset.WithFill(cgtx, style.TableHeaderBackground)
		}
		cgtx.Constraints.Min = image.Point{}
		// The cells are laid out before the grid knows where they go, so
		// the one holding the hover box is remembered and its box moved
		// with its call below, the way its marks are.
		hoverCell := -1
		for ci, cell := range row {
			if ci >= cols {
				break
			}
			cgtx.Constraints.Max.X = widths[ci]
			from := len(d.find.found)
			seq := d.hover.seq
			calls[ci], sizes[ci] = d.cell(cgtx, shaper, style, skey, cell, ri == 0)
			marks[ci] = [2]int{from, len(d.find.found)}
			if d.hover.seq != seq {
				hoverCell = ci
			}
			rowH = max(rowH, sizes[ci].Y)
		}
		if ri == 0 {
			paint.FillShape(gtx.Ops, style.TableHeaderBackground, clip.Rect{
				Min: image.Pt(border, y),
				Max: image.Pt(tableW-border, y+rowH+2*pad),
			}.Op())
		}
		x := border
		for ci := range min(len(row), cols) {
			dx := 0
			switch t.Alignments[ci] {
			case AlignCenter:
				dx = max((widths[ci]-sizes[ci].X)/2, 0)
			case AlignRight:
				dx = max(widths[ci]-sizes[ci].X, 0)
			}
			// Clip to the padded cell box so degenerate content can never
			// paint across the rule into the neighbouring column.
			cl := clip.Rect{
				Min: image.Pt(x, y),
				Max: image.Pt(x+2*pad+widths[ci], y+2*pad+rowH),
			}.Push(gtx.Ops)
			tr := op.Offset(image.Pt(x+pad+dx, y+pad)).Push(gtx.Ops)
			calls[ci].Add(gtx.Ops)
			tr.Pop()
			cl.Pop()
			d.shiftRange(marks[ci][0], marks[ci][1], image.Pt(x+pad+dx, y+pad))
			if ci == hoverCell {
				d.hover.box = d.hover.box.Add(image.Pt(x+pad+dx, y+pad))
			}
			x += widths[ci] + 2*pad + border
		}
		y += rowH + 2*pad
	}
	hline()
	tableH := y

	x := 0
	for ci := 0; ci <= cols; ci++ {
		paint.FillShape(gtx.Ops, style.TableBorder, clip.Rect{
			Min: image.Pt(x, 0),
			Max: image.Pt(x+border, tableH),
		}.Op())
		if ci < cols {
			x += border + widths[ci] + 2*pad
		}
	}
	return layout.Dimensions{Size: image.Pt(tableW, tableH)}
}

// image renders a block image through the style's provider, scaled down (never
// up) to fit the width constraint. Without a provider, or when it fails, the
// alt text — or the URL when the alt is empty — renders as an italic
// paragraph. The provider result is cached per block.
func (d *Document) image(gtx layout.Context, shaper *text.Shaper, style Style, n *Image) layout.Dimensions {
	st, cached := d.images[n]
	if !cached {
		if wp, ok := style.Images.(WidgetImageProvider); ok {
			if w, err := wp.ImageWidget(n.URL); err == nil && w != nil {
				st = imageState{widget: w, ok: true}
			}
		}
		if !st.ok && style.Images != nil {
			if img, err := style.Images.Image(n.URL); err == nil && img != nil {
				st = imageState{src: paint.NewImageOp(img), ok: true}
			}
		}
		d.images[n] = st
	}
	if !st.ok {
		alt := n.Alt
		if alt == "" {
			alt = n.URL
		}
		spans := []paragraph.SpanStyle{{Content: alt, Style: font.Italic}}
		return paragraph.Layout(gtx, d.textState(n), shaper, style.Text, spans)
	}
	if st.widget != nil {
		return st.widget(gtx)
	}
	return widget.Image{
		Src:      st.src,
		Fit:      widget.ScaleDown,
		Position: layout.NW,
	}.Layout(gtx)
}

// listBlock renders a list's items as number-or-bullet-plus-content rows;
// nested lists recurse through the item content column, indenting by their own
// column per level.
//
// A whole list is one block of the reading flow, so the reading rhythm stands
// above and below it and nowhere inside it: the items are spaced by the list's
// own compact stop, and so are the blocks within an item — a continuation
// paragraph, or the nested list a deeper level opens with. Spacing those by
// the block gap would put as much air between an item and its own sub-items as
// between two paragraphs, which reads as several lists rather than one.
func (d *Document) listBlock(gtx layout.Context, shaper *text.Shaper, style Style, l *List) layout.Dimensions {
	gap := gtx.Dp(style.space(unit.Dp(tokens.Spacing.S1)))
	style = style.compact(style.space(unit.Dp(tokens.Spacing.S2)))
	// Every item's first line is set in the same style, so two readings serve
	// the whole list: the body line, and the line that holds inline code.
	plain := firstLine(gtx, shaper, style, false)
	var withCode *lineGeometry
	col := listColumn(gtx, shaper, style, l)
	cgtx := gtx
	cgtx.Constraints.Min = image.Point{}
	cgtx.Constraints.Max.X = max(cgtx.Constraints.Max.X-col, 0)
	var size image.Point
	for i, item := range l.Items {
		from := len(d.find.found)
		leave := d.linkInto(image.Pt(0, size.Y))
		tr := op.Offset(image.Pt(0, size.Y)).Push(gtx.Ops)
		line := plain
		if firstLineHoldsCode(cgtx, shaper, style, item.Blocks) {
			if withCode == nil {
				g := firstLine(gtx, shaper, style, true)
				withCode = &g
			}
			line = *withCode
		}
		dims := d.listItem(gtx, shaper, style, l, item, i, line, plain, col)
		tr.Pop()
		leave()
		d.shift(from, image.Pt(0, size.Y))
		size.Y += dims.Size.Y
		if i < len(l.Items)-1 {
			size.Y += gap
		}
		size.X = max(size.X, dims.Size.X)
	}
	return layout.Dimensions{Size: size}
}

// listItem renders one item: its number, bullet, or task checkbox in a column
// col wide, then the content blocks beside it. line is the geometry of the
// item's first text line, which anchors the number, bullet, or checkbox, and
// plain is the geometry of a body line, which the number draws on by itself;
// col comes from the list, so every item of one list sets its content at the
// same edge.
func (d *Document) listItem(gtx layout.Context, shaper *text.Shaper, style Style, l *List, item *ListItem, i int, line, plain lineGeometry, col int) layout.Dimensions {
	cgtx := gtx
	cgtx.Constraints.Min = image.Point{}
	cgtx.Constraints.Max.X = max(cgtx.Constraints.Max.X-col, 0)
	from := len(d.find.found)
	leave := d.linkInto(image.Pt(col, 0))
	macro := op.Record(gtx.Ops)
	content := d.column(cgtx, shaper, style, item.Blocks)
	call := macro.Stop()
	leave()
	d.shift(from, image.Pt(col, 0))

	switch {
	case item.Task:
		d.drawTask(gtx, style, item, line.center)
	case l.Ordered:
		mgtx := gtx
		mgtx.Constraints.Min = image.Point{}
		mgtx.Constraints.Max.X = col
		// The number shares the baseline of the line beside it.
		nt := op.Offset(image.Pt(0, line.baseline-plain.baseline)).Push(gtx.Ops)
		paragraph.Render(shaper, style.Text, []paragraph.SpanStyle{{Content: listNumber(l, i)}}, paragraph.Idle())(mgtx)
		nt.Pop()
	default:
		drawBullet(gtx, style, line.center)
	}

	tr := op.Offset(image.Pt(col, 0)).Push(gtx.Ops)
	call.Add(gtx.Ops)
	tr.Pop()

	h := max(content.Size.Y, line.height)
	return layout.Dimensions{Size: image.Pt(col+content.Size.X, h)}
}

// listNumber is what an ordered list sets beside its item i: the item's number
// and the period after it.
func listNumber(l *List, i int) string { return fmt.Sprintf("%d.", l.Start+i) }

// listColumn is the width of the column an item's number, bullet, or checkbox
// stands in, shared by every item of the list.
//
// It is [Style.Indent], and for a numbered list no less than the widest number
// the list sets plus the gap that number keeps from the content: an indent
// sized for a digit and a period holds neither the three-digit number a long
// list reaches nor the same digits set at a heading's size, and a number given
// less room than it needs loses its period and paints over the words beside
// it. The widest number is measured rather than counted in digits, because a
// face is free to set its figures at different widths.
//
// The gap is one spacing step, which a digit and a period leave inside the
// default indent: a list numbered within one digit keeps the column it always
// had. One column for the whole list is what lines the items' content edges up
// with each other; a nested list measures its own.
func listColumn(gtx layout.Context, shaper *text.Shaper, style Style, l *List) int {
	col := gtx.Dp(style.Indent)
	if !l.Ordered {
		return col
	}
	gap := gtx.Dp(style.space(unit.Dp(tokens.Spacing.S2)))
	for i, item := range l.Items {
		if item.Task {
			// A task item sets a checkbox in the column, not its number.
			continue
		}
		col = max(col, measureText(gtx, shaper, style, listNumber(l, i))+gap)
	}
	return col
}

// measureText is the width the style's text takes with nothing to wrap
// against, shaped through the path that draws it so the two agree.
func measureText(gtx layout.Context, shaper *text.Shaper, style Style, s string) int {
	gtx.Constraints = layout.Constraints{Max: image.Pt(1<<16, 1<<16)}
	macro := op.Record(gtx.Ops)
	dims := paragraph.Render(shaper, style.Text, []paragraph.SpanStyle{{Content: s}}, paragraph.Idle())(gtx)
	macro.Stop()
	return dims.Size.X
}

// lineGeometry is the vertical geometry of an item's first text line, in
// pixels below the item's top.
type lineGeometry struct {
	// height is the whole line box: the paragraph's line height, or the
	// shaped ascent plus descent where that is the taller of the two.
	height int
	// baseline is the line's baseline.
	baseline int
	// center is the middle of the cap band: the strip from the tops of the
	// capitals down to the baseline.
	center int
}

// capProbe is the string firstLine shapes to read the body face's cap height.
// A capital with flat terminals gives the band its true top, free of the
// overshoot a round letter adds.
const capProbe = "H"

// firstLine reports where an item's first text line sits, so a marker beside
// it can be hung from the drawn line rather than from an approximation of
// it. Shaping is the only honest source: a line is taller than its text size
// by the leading the face asks for, so anchoring to the size alone rides
// every marker high — most visibly the checkbox, which is nearly as tall as
// the text and so has the least room to hide the error.
//
// The anchor is the centre of the body face's cap band, not of the line's
// whole extent. Ascenders and descenders come and go with the words, which
// would make a marker wander from line to line; the capitals' band is where a
// line's weight sits whatever it says.
//
// The baseline is the one the paragraph draws. Every segment on a line shares
// one baseline, set by the tallest ascent on the line. withCode reports that
// the first line holds inline code, whose face asks for its own ascent and
// descent at the Code role's size; firstLine then folds those in exactly as
// the paragraph does.
//
// The line box the paragraph sets its lines in is part of that agreement. A
// paragraph whose style names a line height taller than its shaped metrics
// splits the surplus around the glyphs, half above and half below, so its first
// baseline sits half a leading lower than the metrics alone would put it —
// and a marker anchored to the metrics alone would ride exactly that far
// high. The same split is applied here, on the same rounding, so the anchor
// tracks the line whatever box it is set in.
func firstLine(gtx layout.Context, shaper *text.Shaper, style Style, withCode bool) lineGeometry {
	px := gtx.Sp(style.Text.Size)
	g, ok := shapeProbe(gtx, shaper, font.Font{}, px)
	if !ok {
		// No face could shape the probe: fall back to the text size, which is
		// at least the right order of magnitude.
		return lineGeometry{height: px, center: px / 2}
	}
	// Glyph bounds are relative to the dot, y down, so the cap band reaches
	// -Bounds.Min.Y above the baseline. The paragraph takes a segment's
	// ascent from its first glyph's document y and its height from the
	// ascent and descent rounded outwards; the same two readings are made
	// here.
	capBand := -g.Bounds.Min.Y
	ascent := int(g.Y)
	descent := g.Ascent.Ceil() + g.Descent.Ceil() - ascent
	if withCode && style.Mono != "" {
		size := style.CodeSize
		if size == 0 {
			size = style.Text.Size
		}
		if c, ok := shapeProbe(gtx, shaper, font.Font{Typeface: style.Mono}, gtx.Sp(size)); ok {
			ascent = max(ascent, int(c.Y))
			descent = max(descent, c.Ascent.Ceil()+c.Descent.Ceil()-int(c.Y))
		}
	}
	natural := ascent + descent
	height := natural
	above := 0
	if box := gtx.Sp(style.Text.LineHeight); box > natural {
		above = (box - natural) / 2
		height = box
	}
	return lineGeometry{
		height:   height,
		baseline: above + ascent,
		center:   (fixed.I(above+ascent) - capBand/2).Round(),
	}
}

// shapeProbe shapes [capProbe] in face f at px pixels per em and returns its
// one glyph.
func shapeProbe(gtx layout.Context, shaper *text.Shaper, f font.Font, px int) (text.Glyph, bool) {
	shaper.LayoutString(text.Parameters{
		Font:    f,
		PxPerEm: fixed.I(px),
		Locale:  gtx.Locale,
	}, capProbe)
	g, ok := shaper.NextGlyph()
	// Drain the run so the shaper is not left mid-iteration for its next
	// caller.
	for more := ok; more; {
		_, more = shaper.NextGlyph()
	}
	return g, ok
}

// firstLineHoldsCode reports whether the first line an item's content draws
// holds inline code. Only a paragraph opening the item can put code there.
// Where the code lands is a result of the wrapping, so the paragraph is laid
// out at the content's width with an unpainted fill over each code span, and
// a fill reported on the first line answers the question.
func firstLineHoldsCode(gtx layout.Context, shaper *text.Shaper, style Style, blocks []Block) bool {
	if len(blocks) == 0 {
		return false
	}
	p, ok := blocks[0].(*Paragraph)
	if !ok {
		return false
	}
	spans := style.spanStyles(p.Spans, font.Normal)
	code := false
	for i, sp := range p.Spans {
		if sp.Code {
			spans[i].Fills = []paragraph.Fill{{Start: 0, End: len(spans[i].Content)}}
			code = true
		}
	}
	if !code {
		return false
	}
	onFirst := false
	ps := style.Text
	ps.OnFill = func(_, _ int, r image.Rectangle) {
		if r.Min.Y == 0 {
			onFirst = true
		}
	}
	macro := op.Record(gtx.Ops)
	paragraph.Render(shaper, ps, spans, paragraph.Idle())(gtx)
	macro.Stop()
	return onFirst
}

// drawBullet paints an unordered item's bullet: a small filled disc centred
// on the first text line. The disc and its place follow the text size. The
// diameter is the disc's diameter at the platform's text size times the
// ratio, rounded once, so the disc grows at each step and does not stay at
// one size where a rounded radius would.
func drawBullet(gtx layout.Context, style Style, center int) {
	d := 2 * gtx.Dp(unit.Dp(2.5))
	if !style.TextSize.IsPlatform() {
		d = int(math.Round(float64(d) * float64(style.TextSize.Ratio())))
	}
	cx := gtx.Dp(style.space(unit.Dp(4)))
	minX, minY := cx-d/2, center-d/2
	paint.FillShape(gtx.Ops, style.Text.Color, clip.Ellipse{
		Min: image.Pt(minX, minY),
		Max: image.Pt(minX+d, minY+d),
	}.Op(gtx.Ops))
}

// drawTask paints a task item's checkbox and, when [Style.OnTaskClick] is
// set, registers the drawn box as a hit target. With a nil hook
// the paint path is the only ops, so idle pixels do not move.
func (d *Document) drawTask(gtx layout.Context, style Style, item *ListItem, center int) {
	drawCheckbox(gtx, style, item.Checked, center)
	if style.OnTaskClick == nil {
		return
	}
	d.taskInput(gtx, style, item, center)
}

// taskState is the per-checkbox persistent interaction state. Its pointer
// identity doubles as the checkbox's focus/event tag.
type taskState struct {
	click      gesture.Click
	pressedKey key.Name
}

// taskClick returns the persistent click/focus state for a task item.
func (d *Document) taskClick(item *ListItem) *taskState {
	s, ok := d.tasks[item]
	if !ok {
		s = &taskState{}
		d.tasks[item] = s
	}
	return s
}

// taskInput drains pointer and keyboard activation for one task checkbox and
// registers its hit target over the drawn box. The paint has
// already been committed; the clip here is an event area, not a draw clip,
// so the stroked outline is not cropped.
func (d *Document) taskInput(gtx layout.Context, style Style, item *ListItem, center int) {
	st := d.taskClick(item)
	d.taskEvents(gtx, style, item, st)
	sz := taskBoxSize(gtx, style)
	top := max(center-sz/2, 0)
	defer op.Offset(image.Pt(0, top)).Push(gtx.Ops).Pop()
	defer clip.Rect{Max: image.Pt(sz, sz)}.Push(gtx.Ops).Pop()
	semantic.Button.Add(gtx.Ops)
	st.click.Add(gtx.Ops)
	event.Op(gtx.Ops, st)
	pointershape.OverSize(gtx.Ops, image.Pt(sz, sz), pointer.CursorPointer)
	// Filters for a first-layout checkbox must register this frame or the
	// router would drop events arriving before the next one.
	d.taskEvents(gtx, style, item, st)
}

// taskEvents drains this frame's events for a registered checkbox: pointer
// click or Space/Enter while focused → style.OnTaskClick(gtx, item).
func (d *Document) taskEvents(gtx layout.Context, style Style, item *ListItem, st *taskState) {
	for {
		e, ok := st.click.Update(gtx.Source)
		if !ok {
			break
		}
		if e.Kind == gesture.KindClick {
			style.OnTaskClick(gtx, item)
		}
	}
	for {
		e, ok := gtx.Event(
			key.FocusFilter{Target: st},
			key.Filter{Focus: st, Name: key.NameReturn},
			key.Filter{Focus: st, Name: key.NameSpace},
		)
		if !ok {
			break
		}
		switch e := e.(type) {
		case key.FocusEvent:
			if e.Focus {
				st.pressedKey = ""
			}
		case key.Event:
			if !gtx.Focused(st) {
				break
			}
			if e.Name != key.NameReturn && e.Name != key.NameSpace {
				break
			}
			switch e.State {
			case key.Press:
				st.pressedKey = e.Name
			case key.Release:
				if st.pressedKey != e.Name {
					break
				}
				st.pressedKey = ""
				style.OnTaskClick(gtx, item)
			}
		}
	}
}

// drawCheckbox paints a task item's checkbox, centred on the first text line:
// a rounded outline in [Style.CheckboxBorder] when unchecked, and when
// checked a box filled with [Style.CheckboxFill] carrying a
// [Style.CheckmarkColor] tick. The two states are two colours because they
// are drawn on two different surfaces — the outline goes straight onto the
// page and is measured against it, the fill covers the page and is measured
// against the
// tick it carries. Interaction is [Style.OnTaskClick], not this paint.
func drawCheckbox(gtx layout.Context, style Style, checked bool, center int) {
	sz := taskBoxSize(gtx, style)
	top := max(center-sz/2, 0)
	tr := op.Offset(image.Pt(0, top)).Push(gtx.Ops)
	defer tr.Pop()
	box := clip.UniformRRect(image.Rectangle{Max: image.Pt(sz, sz)}, gtx.Dp(unit.Dp(tokens.Radius.Sm)))
	if !checked {
		paint.FillShape(gtx.Ops, style.CheckboxBorder, clip.Stroke{
			Path:  box.Path(gtx.Ops),
			Width: float32(max(gtx.Dp(1), 1)) * 1.5,
		}.Op())
		return
	}
	paint.FillShape(gtx.Ops, style.CheckboxFill, box.Op(gtx.Ops))
	s := float32(sz)
	var p clip.Path
	p.Begin(gtx.Ops)
	p.MoveTo(f32.Pt(0.24*s, 0.52*s))
	p.LineTo(f32.Pt(0.44*s, 0.72*s))
	p.LineTo(f32.Pt(0.78*s, 0.28*s))
	paint.FillShape(gtx.Ops, style.CheckmarkColor, clip.Stroke{
		Path:  p.End(),
		Width: float32(max(gtx.Dp(2), 2)),
	}.Op())
}

// taskBox is the side of a task item's box at the platform's text size. The
// box marks the item as a bullet does, so it follows the text size; its
// outline and its tick keep their widths.
const taskBox = unit.Dp(14)

// taskBoxSize returns the side of a task item's box in pixels, the size the
// box is drawn at and the size of its hit target.
func taskBoxSize(gtx layout.Context, style Style) int {
	return gtx.Dp(style.space(taskBox))
}
