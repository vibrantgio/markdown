package markdown_test

import (
	"image"
	stdcolor "image/color"
	"math"
	"strings"
	"testing"

	"gioui.org/layout"
	"gioui.org/op"
	"gioui.org/unit"

	"github.com/vibrantgio/components/golden"
	"github.com/vibrantgio/markdown"
	"github.com/vibrantgio/theme/tokens"
)

// textSizes are the three text sizes the tests and goldens take: the
// smallest, the platform's and the largest.
var textSizes = []struct {
	name string
	size tokens.TextSize
}{
	{"smallest", tokens.TextSizeSmallest},
	{"platform", 0},
	{"largest", tokens.TextSizeLargest},
}

func near(a, b, tol float32) bool { return math.Abs(float64(a-b)) <= float64(tol) }

// TestEachBlockKeepsItsRoleAtEachTextSize checks the sizes a layout uses
// against the theme's own roles at the text size: the body, the six heading
// levels and code. A heading stays larger than the body.
func TestEachBlockKeepsItsRoleAtEachTextSize(t *testing.T) {
	for _, ts := range textSizes {
		t.Run(ts.name, func(t *testing.T) {
			style := markdown.FromTokens(tokens.PlatformLight, tokens.DefaultTypography, stdcolor.NRGBA{})
			style.TextSize = ts.size
			got := markdown.Sized(style)
			want := tokens.DefaultTypography.AtTextSize(ts.size)
			if got.Text.Size != unit.Sp(want.Body.Size) || got.Text.LineHeight != unit.Sp(want.Body.LineHeight) {
				t.Errorf("body %v/%v, want %v/%v", got.Text.Size, got.Text.LineHeight, want.Body.Size, want.Body.LineHeight)
			}
			for i, h := range want.DocumentHeadings {
				if got.HeadingSizes[i] != unit.Sp(h.Size) || got.HeadingLineHeights[i] != unit.Sp(h.LineHeight) {
					t.Errorf("heading %d %v/%v, want %v/%v", i+1, got.HeadingSizes[i], got.HeadingLineHeights[i], h.Size, h.LineHeight)
				}
				if i < 3 && got.HeadingSizes[i] <= got.Text.Size {
					t.Errorf("heading %d at %v is not larger than the body at %v", i+1, got.HeadingSizes[i], got.Text.Size)
				}
			}
			if got.CodeSize != unit.Sp(want.Code.Size) {
				t.Errorf("code %v, want %v", got.CodeSize, want.Code.Size)
			}
		})
	}
}

// TestTheSpacesBetweenBlocksFollowTheText checks that the block rhythm at a
// text size is the rhythm the theme's typography at that size derives, and
// that the indent and the measure change in the same proportion. The page's
// margins against the viewport do not change.
func TestTheSpacesBetweenBlocksFollowTheText(t *testing.T) {
	const tol = 1e-3
	for _, ts := range textSizes {
		t.Run(ts.name, func(t *testing.T) {
			style := markdown.FromTokens(tokens.PlatformLight, tokens.DefaultTypography, stdcolor.NRGBA{})
			style.Measure, style.Gutter, style.StartSpace, style.EndSpace = 600, 24, 24, 24
			style.TextSize = ts.size
			got := markdown.Sized(style)
			want := markdown.FromTokens(tokens.PlatformLight, tokens.DefaultTypography.AtTextSize(ts.size), stdcolor.NRGBA{})
			r := unit.Dp(ts.size.Ratio())
			if !near(float32(got.BlockGap), float32(want.BlockGap), tol) {
				t.Errorf("block gap %v, want %v", got.BlockGap, want.BlockGap)
			}
			if !near(float32(got.ListSpaceAbove), float32(want.ListSpaceAbove), tol) {
				t.Errorf("list seam %v, want %v", got.ListSpaceAbove, want.ListSpaceAbove)
			}
			for i := range want.HeadingSpaceAbove {
				if !near(float32(got.HeadingSpaceAbove[i]), float32(want.HeadingSpaceAbove[i]), tol) ||
					!near(float32(got.HeadingSpaceBelow[i]), float32(want.HeadingSpaceBelow[i]), tol) {
					t.Errorf("heading %d space %v/%v, want %v/%v", i+1,
						got.HeadingSpaceAbove[i], got.HeadingSpaceBelow[i], want.HeadingSpaceAbove[i], want.HeadingSpaceBelow[i])
				}
			}
			if !near(float32(got.Indent), float32(unit.Dp(tokens.Spacing.S6)*r), tol) {
				t.Errorf("indent %v, want %v", got.Indent, unit.Dp(tokens.Spacing.S6)*r)
			}
			if !near(float32(got.Measure), float32(600*r), tol) {
				t.Errorf("measure %v, want %v", got.Measure, 600*r)
			}
			if got.Gutter != 24 || got.StartSpace != 24 || got.EndSpace != 24 {
				t.Errorf("page margins %v/%v/%v changed, want 24 each", got.Gutter, got.StartSpace, got.EndSpace)
			}
		})
	}
}

// TestTheTextSizeAppliesOnce checks that a style the document has sized
// keeps its sizes when it is sized again, as an inner layout call does.
func TestTheTextSizeAppliesOnce(t *testing.T) {
	style := markdown.FromTokens(tokens.PlatformLight, tokens.DefaultTypography, stdcolor.NRGBA{})
	style.TextSize = tokens.TextSizeLargest
	once := markdown.Sized(style)
	twice := markdown.Sized(once)
	if once.Text.Size != twice.Text.Size || once.BlockGap != twice.BlockGap || once.Indent != twice.Indent {
		t.Errorf("sized twice: %v/%v/%v, once: %v/%v/%v",
			twice.Text.Size, twice.BlockGap, twice.Indent, once.Text.Size, once.BlockGap, once.Indent)
	}
}

// textSizeColumnHeight lays the document out as a column at the text size and
// returns its height in pixels.
func textSizeColumnHeight(t *testing.T, src string, s tokens.TextSize) int {
	t.Helper()
	style := markdown.FromTokens(tokens.PlatformLight, tokens.DefaultTypography, stdcolor.NRGBA{})
	style.TextSize = s
	var ops op.Ops
	gtx := layout.Context{
		Metric:      unit.Metric{PxPerDp: 1, PxPerSp: 1},
		Constraints: layout.Constraints{Max: image.Pt(4000, 1<<20)},
		Ops:         &ops,
	}
	return markdown.NewDocument(markdown.Parse([]byte(src))).LayoutColumn(gtx, defaultShaper(t), style).Size.Y
}

// TestTheDocumentGrowsInTheTextSizesProportion lays a document out wide
// enough that no line wraps, so its height follows the text size alone. Its
// height changes in the text size's proportion, within the pixels the
// layout rounds each line and space to.
func TestTheDocumentGrowsInTheTextSizesProportion(t *testing.T) {
	src := textSizeSource
	base := textSizeColumnHeight(t, src, 0)
	for _, s := range []tokens.TextSize{tokens.TextSizeSmallest, tokens.TextSizeLargest} {
		got := textSizeColumnHeight(t, src, s)
		want := float64(base) * float64(s.Ratio())
		if math.Abs(float64(got)-want) > want*0.04 {
			t.Errorf("at %v pt the document is %d px, want %.0f px within 4%%", s.Points(), got, want)
		}
	}
}

// longParagraphs is a document of paragraphs each many lines tall in a
// narrow viewport, so a page move lands inside a paragraph.
func longParagraphs() string {
	para := strings.Repeat("The reader keeps the place in the text. ", 40)
	var b strings.Builder
	for i := 0; i < 12; i++ {
		b.WriteString(para)
		b.WriteString("\n\n")
	}
	return b.String()
}

// TestATextSizeChangeKeepsTheBlockAtTheTop pages deep into a paragraph and
// changes the text size from the largest to the smallest in one step and
// back, as the slider can. The paragraph at the top of the viewport stays at
// the top on each frame, and the change back returns the viewport to the
// offset it had.
func TestATextSizeChangeKeepsTheBlockAtTheTop(t *testing.T) {
	r := newReader(t, longParagraphs(), image.Pt(240, 120))
	r.style.TextSize = tokens.TextSizeLargest
	r.seatAt(5)
	r.frame()
	// Page down while the viewport stays in the sixth paragraph, and keep
	// the deepest place that is still in it.
	for {
		r.doc.PageDown()
		r.frame()
		if r.pos().First != 5 {
			r.doc.PageUp()
			r.frame()
			break
		}
	}
	before := r.pos()
	if before.First != 5 || before.Offset <= 0 {
		t.Fatalf("set-up: position %+v, want inside block 5", before)
	}
	for _, step := range []tokens.TextSize{tokens.TextSizeSmallest, tokens.TextSizeLargest} {
		from := r.style.TextSize
		r.style.TextSize = step
		for frame := range 2 {
			r.frame()
			if got := r.pos(); got.First != 5 {
				t.Fatalf("%v pt to %v pt, frame %d: block %d at the top, want 5", from.Points(), step.Points(), frame, got.First)
			}
		}
		if got := r.pos(); got.Offset <= 0 {
			t.Errorf("%v pt to %v pt: offset %d, want inside the block", from.Points(), step.Points(), got.Offset)
		}
	}
	if got := r.pos(); math.Abs(float64(got.Offset-before.Offset)) > 2 {
		t.Errorf("back at the largest text size: offset %d, want %d", got.Offset, before.Offset)
	}
}

// TestATextSizeChangeAtTheEndKeepsTheEnd changes the text size with the
// document scrolled to its end: the viewport still shows the end.
func TestATextSizeChangeAtTheEndKeepsTheEnd(t *testing.T) {
	r := newReader(t, longParagraphs(), image.Pt(240, 120))
	r.frame()
	r.doc.ScrollToEnd()
	r.frame()
	for _, s := range []tokens.TextSize{tokens.TextSizeSmallest, tokens.TextSizeLargest} {
		r.style.TextSize = s
		r.frame()
		r.frame()
		p := r.pos()
		if p.First+p.Count != len(r.blocks) {
			t.Errorf("at %v pt the viewport shows blocks %d to %d of %d, want the last", s.Points(), p.First, p.First+p.Count, len(r.blocks))
		}
		if p.BeforeEnd {
			t.Errorf("at %v pt the viewport is before the end", s.Points())
		}
	}
}

// TestATextSizeChangeRedrawsWhatTheDocumentHolds lays a table, code and a
// list out at the platform's text size and then at the largest on the same
// document. The second picture is the picture a new document draws at the
// largest text size, so nothing measured at the first size stays.
func TestATextSizeChangeRedrawsWhatTheDocumentHolds(t *testing.T) {
	shaper := defaultShaper(t)
	blocks := markdown.Parse([]byte(textSizeSource))
	size := image.Pt(520, 900)
	style := markdown.FromTokens(tokens.PlatformLight, tokens.DefaultTypography, stdcolor.NRGBA{})
	d := markdown.NewDocument(blocks)
	golden.Capture(t, size, themed(d, shaper, style, tokens.PlatformLight))
	style.TextSize = tokens.TextSizeLargest
	held := golden.Capture(t, size, themed(d, shaper, style, tokens.PlatformLight))
	fresh := golden.Capture(t, size, themed(markdown.NewDocument(blocks), shaper, style, tokens.PlatformLight))
	if n := golden.PixelDiff(held, fresh); n != 0 {
		t.Errorf("the held document differs from a new one in %d pixels", n)
	}
}

// textSizeSource is the document the text size tests and goldens draw:
// headings, body with inline code, a list, a task list, a quote, a code
// block and a table.
const textSizeSource = "# Text size\n\n" +
	"The text of a document follows the text size, and `code` follows it too.\n\n" +
	"## A list\n\n" +
	"The list keeps its indent in proportion:\n\n" +
	"- one item\n" +
	"- another item\n\n" +
	"1. first\n" +
	"2. second\n\n" +
	"- [ ] an open task\n" +
	"- [x] a done task\n\n" +
	"### A quote\n\n" +
	"> A quoted line keeps its inset.\n\n" +
	"```go\nfunc main() {\n\tprintln(\"hello\")\n}\n```\n\n" +
	"| Role | Size |\n" +
	"|:-----|-----:|\n" +
	"| Body | 13 |\n" +
	"| `Code` | 13 |\n"

// TestTextSizeGolden records or diffs a document with headings, body, a
// list, a task list, a quote, code and a table at the smallest, the
// platform's and the largest text size, in light and in dark. Gio's label
// rounds each text size to whole pixels, so the proportion holds to the
// pixel.
func TestTextSizeGolden(t *testing.T) {
	shaper := defaultShaper(t)
	blocks := markdown.Parse([]byte(textSizeSource))
	size := image.Pt(520, 860)
	schemes := []struct {
		name   string
		colors tokens.PlatformColors
	}{
		{"light", tokens.PlatformLight},
		{"dark", tokens.PlatformDark},
	}
	for _, ts := range textSizes {
		for _, sc := range schemes {
			name := "textsize-" + ts.name + "-" + sc.name
			t.Run(name, func(t *testing.T) {
				style := markdown.FromTokens(sc.colors, tokens.DefaultTypography, stdcolor.NRGBA{})
				style.TextSize = ts.size
				d := markdown.NewDocument(blocks)
				golden.Render(t, name, size, themed(d, shaper, style, sc.colors))
			})
		}
	}
}
