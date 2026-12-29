package menu

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/mattn/go-runewidth"
	"github.com/sahilm/fuzzy"

	"github.com/schowave/llmenu/internal/catalog"
	"github.com/schowave/llmenu/internal/table"
)

// Sort keys, cycled with Tab. The benchmark keys are the values of
// bench.metric; "price" sorts by output price, most expensive first, like
// `llmenu list --sort price`.
var sortKeys = append(slices.Clone(catalog.Metrics), "price")

var sortLabels = map[string]string{"intel": "INTEL", "tb4": "TB4 %", "price": "$OUT/1M"}

// picker is the bubbletea model of the menu.
type picker struct {
	models []catalog.Model
	opt    Options
	st     styles

	sortKey  string
	order    []int         // indices into models, in the current sort order
	query    string        // what has been typed
	shown    []int         // indices into models that match the query, in sort order
	matches  map[int][]int // model index -> matched rune positions in its name
	cursor   int           // position in shown
	offset   int           // first visible row
	width    int
	height   int
	maxScore map[string]float64 // best value per benchmark, for highlighting
	tb4      bool               // a model has a Terminal-Bench score (needs a Pro key)
	scores   bool               // a model has any sortable score, not only a speed

	chosen  int // model index once Enter was pressed, else -1
	aborted bool
}

func newPicker(models []catalog.Model, opt Options, st styles) *picker {
	p := &picker{models: models, opt: opt, st: st, chosen: -1, width: 120, height: 30, maxScore: map[string]float64{}}
	for _, key := range catalog.Metrics {
		for _, m := range models {
			if v := m.Score(key); v != nil && *v > p.maxScore[key] {
				p.maxScore[key] = *v
			}
		}
	}
	p.tb4, p.scores = catalog.HasScore(models, "tb4"), catalog.HasAnyScore(models)
	// The caller already sorted the models; keep that order until Tab is
	// pressed, but show which column it corresponds to.
	p.sortKey = "price"
	if p.hasBench() {
		p.sortKey = catalog.Metric(models, cmp.Or(opt.Metric, "intel"))
	}
	p.order = make([]int, len(models))
	for i := range models {
		p.order[i] = i
	}
	p.refilter()
	if opt.Preselect >= 0 && opt.Preselect < len(models) {
		p.moveTo(opt.Preselect)
	}
	return p
}

func (p *picker) hasBench() bool { return p.scores }

func (p *picker) hint(m catalog.Model) string {
	if p.opt.Hint == nil {
		return ""
	}
	return p.opt.Hint(m)
}

// current is the model index under the cursor, or -1 without matches.
func (p *picker) current() int {
	if p.cursor < 0 || p.cursor >= len(p.shown) {
		return -1
	}
	return p.shown[p.cursor]
}

// moveTo puts the cursor on model index i if it is shown.
func (p *picker) moveTo(i int) {
	if pos := slices.Index(p.shown, i); pos >= 0 {
		p.cursor = pos
	}
	p.scroll()
}

// refilter applies the query and keeps the sort order (not the match score),
// so the table stays predictable while typing.
func (p *picker) refilter() {
	keep := p.current()
	p.matches = map[int][]int{}
	if p.query == "" {
		p.shown = slices.Clone(p.order)
	} else {
		names := make([]string, len(p.models))
		for i, m := range p.models {
			names[i] = m.Name
		}
		for _, f := range fuzzy.Find(p.query, names) {
			p.matches[f.Index] = f.MatchedIndexes
		}
		p.shown = p.shown[:0]
		for _, i := range p.order {
			if _, ok := p.matches[i]; ok {
				p.shown = append(p.shown, i)
			}
		}
	}
	p.cursor = 0
	if keep >= 0 {
		p.moveTo(keep)
	}
	p.scroll()
}

// resort orders by the current sort key, keeping the model under the cursor.
func (p *picker) resort() {
	sorted := slices.Clone(p.models)
	if p.sortKey == "price" {
		catalog.SortByPrice(sorted)
	} else {
		catalog.SortByBench(sorted, p.sortKey)
	}
	byName := map[string]int{}
	for i, m := range p.models {
		byName[m.Name] = i
	}
	p.order = p.order[:0]
	for _, m := range sorted {
		p.order = append(p.order, byName[m.Name])
	}
	p.refilter()
}

// spendMsg carries the budget from Options.SpendLater.
type spendMsg string

// Init asks the terminal for its background, so the colors suit a light or
// dark terminal (until the answer, they suit a dark one), and starts
// fetching the budget.
func (p *picker) Init() tea.Cmd {
	return tea.Batch(tea.RequestBackgroundColor, p.spendCmd())
}

// spendCmd delivers Options.SpendLater as a spendMsg; nil without it.
func (p *picker) spendCmd() tea.Cmd {
	if f := p.opt.SpendLater; f != nil {
		return func() tea.Msg { return spendMsg(f()) }
	}
	return nil
}

func (p *picker) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	if s, ok := msg.(spendMsg); ok {
		if s != "" {
			p.opt.Spend = string(s)
		}
		return p, nil
	}
	switch msg := msg.(type) {
	case tea.BackgroundColorMsg:
		p.st = newStyles(msg.IsDark())
	case tea.WindowSizeMsg:
		p.width, p.height = msg.Width, msg.Height
		p.scroll()
	case tea.PasteMsg:
		// Pasted text goes into the search, as typed text does, but on one
		// line: a line break would match no model and break the layout.
		p.query += strings.Join(strings.Fields(msg.Content), " ")
		p.refilter()
	case tea.KeyPressMsg:
		switch keyName(msg) {
		case "esc", "ctrl+c":
			p.aborted = true
			return p, tea.Quit
		case "enter":
			if i := p.current(); i >= 0 {
				p.chosen = i
				return p, tea.Quit
			}
		case "up", "ctrl+p":
			p.step(-1)
		case "down", "ctrl+n":
			p.step(1)
		case "pgup":
			p.step(-p.rows())
		case "pgdown":
			p.step(p.rows())
		case "home":
			p.step(-len(p.shown))
		case "end":
			p.step(len(p.shown))
		case "tab":
			p.cycleSort(1)
		case "shift+tab":
			p.cycleSort(-1)
		case "backspace":
			if r := []rune(p.query); len(r) > 0 {
				p.query = string(r[:len(r)-1])
				p.refilter()
			}
		case "ctrl+u":
			p.query = ""
			p.refilter()
		default:
			// Printable keys, the space bar included, carry their text.
			if msg.Text != "" {
				p.query += msg.Text
				p.refilter()
			}
		}
	}
	return p, nil
}

// keyName is the key without modifiers that make no difference in the menu:
// Alt, and Shift with Enter or Backspace, which terminals with the Kitty
// keyboard protocol report. The keypad's Enter counts as Enter.
func keyName(k tea.KeyPressMsg) string {
	k.Mod &^= tea.ModAlt
	switch k.Code {
	case tea.KeyKpEnter:
		k.Code = tea.KeyEnter
		k.Mod &^= tea.ModShift
	case tea.KeyEnter, tea.KeyBackspace:
		k.Mod &^= tea.ModShift
	}
	return k.String()
}

func (p *picker) step(n int) {
	if len(p.shown) == 0 {
		return
	}
	p.cursor = min(max(p.cursor+n, 0), len(p.shown)-1)
	p.scroll()
}

// cycleSort skips benchmarks no model has a value for, e.g. Terminal-Bench
// without an Artificial Analysis Pro key.
func (p *picker) cycleSort(dir int) {
	keys := slices.DeleteFunc(slices.Clone(sortKeys), func(k string) bool {
		return k != "price" && !catalog.HasScore(p.models, k)
	})
	i := slices.Index(keys, p.sortKey)
	p.sortKey = keys[(i+dir+len(keys))%len(keys)]
	p.resort()
}

// Layout: search line, header, rows, footer; the preview sits to the right
// when there is room, otherwise below the rows.
const (
	previewMinWidth = 44
	belowPreview    = 4
)

func (p *picker) sidePreview() bool { return p.width-p.tableWidth(p.nameWidth()) >= previewMinWidth }

// rows is the number of visible table rows.
func (p *picker) rows() int {
	n := p.height - 3 // search, header, footer
	if !p.sidePreview() {
		n -= belowPreview + 1
	}
	return max(n, 1)
}

func (p *picker) scroll() {
	rows := p.rows()
	if p.cursor < p.offset {
		p.offset = p.cursor
	}
	if p.cursor >= p.offset+rows {
		p.offset = p.cursor - rows + 1
	}
	p.offset = max(min(p.offset, len(p.shown)-rows), 0)
}

const nameMax = 44

func (p *picker) nameWidth() int {
	w := runewidth.StringWidth("MODEL")
	for _, m := range p.models {
		w = max(w, runewidth.StringWidth(m.Name))
	}
	return min(w, nameMax)
}

// showTB4: Terminal-Bench needs an Artificial Analysis Pro key; without any
// value the column is left out.
func (p *picker) showTB4() bool { return p.tb4 }

// tableWidth: cursor (2) + name + context, prices with tier mark, benchmarks.
func (p *picker) tableWidth(name int) int {
	w := 2 + name + 8 + 9 + 8 + 1 + 7
	if p.showTB4() {
		w += 7
	}
	return w
}

// View draws the menu in the alternate screen.
func (p *picker) View() tea.View {
	v := tea.NewView(p.render())
	v.AltScreen = true
	return v
}

func (p *picker) render() string {
	nw := p.nameWidth()
	var b strings.Builder

	count := fmt.Sprintf("%d/%d", len(p.shown), len(p.models))
	search := p.st.prompt.Render("Search: ") + p.query + p.st.cursorBlock.Render(" ")
	right := p.headerRight(count, p.tableWidth(nw)-lipgloss.Width(search)-2)
	b.WriteString(padRight(search, p.tableWidth(nw)-lipgloss.Width(right)) + right + "\n")
	b.WriteString(p.header(nw) + "\n")

	rows := p.rows()
	var lines []string
	if len(p.shown) == 0 {
		lines = append(lines, p.st.dim.Render("  no model matches "+fmt.Sprintf("%q", p.query)+" (Ctrl-U clears)"))
	}
	for pos := p.offset; pos < len(p.shown) && pos < p.offset+rows; pos++ {
		lines = append(lines, p.row(p.shown[pos], pos == p.cursor, nw))
	}
	for len(lines) < rows {
		lines = append(lines, "")
	}

	var detail string
	if i := p.current(); i >= 0 {
		detail = p.details(i)
	}
	if p.sidePreview() {
		left := lipgloss.NewStyle().Width(p.tableWidth(nw)).Render(strings.Join(lines, "\n"))
		// Height is only a minimum in lipgloss; MaxHeight keeps a long preview
		// from pushing the table off the screen. The width includes the
		// border: the preview ends one column before the screen edge.
		right := p.st.preview.Width(p.width - p.tableWidth(nw) - 2).Height(rows).MaxHeight(rows).Render(detail)
		b.WriteString(lipgloss.JoinHorizontal(lipgloss.Top, left, right) + "\n")
	} else {
		b.WriteString(strings.Join(lines, "\n") + "\n")
		b.WriteString(p.st.dim.Render(strings.Repeat("─", max(p.width, 10))) + "\n")
		b.WriteString(lipgloss.NewStyle().Height(belowPreview).MaxHeight(belowPreview).Render(p.compactDetails()) + "\n")
	}
	b.WriteString(p.footer())
	return b.String()
}

func (p *picker) header(nw int) string {
	col := func(label, key string, width int) string {
		if p.sortKey == key {
			label = "▼" + label
		}
		return fmt.Sprintf("%*s", width, label)
	}
	h := "  " + fmt.Sprintf("%-*s", nw, "MODEL") +
		fmt.Sprintf("%8s", "CONTEXT") + fmt.Sprintf("%9s", "$IN/1M") + col("$OUT/1M", "price", 8) + " " +
		col("INTEL", "intel", 7)
	if p.showTB4() {
		h += col("TB4 %", "tb4", 7)
	}
	return p.st.header.Render(h)
}

func (p *picker) row(i int, selected bool, nw int) string {
	m := p.models[i]
	// Hints (e.g. "not a Claude model") only appear in the preview: every model
	// is a valid choice, so rows are neither marked nor dimmed.
	marker := "  "
	base := p.st.normal
	if selected {
		marker = p.st.marker.Render("▶ ")
		base = p.st.selected
	}
	label := truncate(m.Name, nw)
	name := p.highlight(label, p.matches[i], base)
	// The padding gets the row style too, so the selection bar has no gap.
	pad := base.Render(strings.Repeat(" ", max(nw-runewidth.StringWidth(label), 0)))
	nums := base.Render(fmt.Sprintf("%8s%9s%8s%s", table.Tokens(m.ContextTokens),
		table.Price(m, m.InputPrice), table.Price(m, m.OutputPrice), table.TierMark(m)))
	row := marker + name + pad + nums + p.score(m, "intel", base)
	if p.showTB4() {
		row += p.score(m, "tb4", base)
	}
	return row
}

// score renders a benchmark value; the top values per column are green.
func (p *picker) score(m catalog.Model, key string, base lipgloss.Style) string {
	v := m.Score(key)
	if v == nil {
		return base.Render(fmt.Sprintf("%7s", "-"))
	}
	s := fmt.Sprintf("%7.1f", *v)
	if p.maxScore[key] > 0 && *v >= 0.9*p.maxScore[key] {
		// Foreground set explicitly: Inherit would keep the selected row's own
		// text color and lose the green.
		return base.Foreground(p.st.good.GetForeground()).Render(s)
	}
	return base.Render(s)
}

// highlight marks the matched characters of the name.
func (p *picker) highlight(name string, matched []int, base lipgloss.Style) string {
	if len(matched) == 0 {
		return base.Render(name)
	}
	var b strings.Builder
	for i, r := range []rune(name) {
		if slices.Contains(matched, i) {
			b.WriteString(base.Underline(true).Bold(true).Render(string(r)))
		} else {
			b.WriteString(base.Render(string(r)))
		}
	}
	return b.String()
}

func (p *picker) details(i int) string {
	m := p.models[i]
	d := Details(m, p.hint(m))
	// Most important first: a short terminal cuts the preview at the bottom.
	if p.opt.Note != "" {
		d += "\n" + p.opt.Note + "\n"
	}
	d += "\nColumns\n" +
		"  CONTEXT  context window\n" +
		"  $/1M     price per million input/output tokens;\n" +
		"           * more for long prompts, free: costs nothing\n" +
		"  INTEL    Intelligence Index\n" +
		"  TB4 %    Terminal-Bench v4, tasks solved (Pro key)\n"
	return d
}

// compactDetails is the preview for narrow terminals.
func (p *picker) compactDetails() string {
	i := p.current()
	if i < 0 {
		return ""
	}
	m := p.models[i]
	lines := []string{
		p.st.header.Render(m.Name) + p.st.dim.Render("  → "+m.Target),
		fmt.Sprintf("context %s · output %s · %s in / %s out per 1M tokens%s",
			table.Tokens(m.ContextTokens), table.Tokens(m.MaxOutputTokens),
			table.Price(m, m.InputPrice), table.Price(m, m.OutputPrice), strings.TrimSpace(table.TierMark(m))),
	}
	if h := p.hint(m); h != "" {
		lines = append(lines, "Note: "+h)
	}
	if p.opt.Note != "" {
		lines = append(lines, p.st.dim.Render(p.opt.Note))
	}
	return strings.Join(lines, "\n")
}

func (p *picker) footer() string {
	sortHint := ""
	if p.hasBench() {
		sortHint = " · tab sort (" + sortLabels[p.sortKey] + ")"
	}
	tip := ""
	if !p.hasBench() {
		tip = " · no quality scores yet: run llmenu bench"
	}
	// Drop the least important hints first when the terminal is narrow; the
	// benchmark tip stays as long as possible.
	for _, keys := range []string{
		"↑↓ move · enter select · esc cancel · type to search" + sortHint + tip,
		"↑↓ move · enter select · esc cancel" + sortHint + tip,
		"↑↓ enter esc" + strings.Replace(sortHint, " · tab sort", " · tab", 1) + tip,
		"↑↓ enter esc" + strings.Replace(sortHint, " · tab sort", " · tab", 1),
	} {
		if f := p.st.dim.Render(keys); lipgloss.Width(f) <= p.width {
			return f
		}
	}
	return ansi.Truncate(p.st.dim.Render("↑↓ enter esc"), p.width, "…")
}

func truncate(s string, w int) string {
	if runewidth.StringWidth(s) <= w {
		return s
	}
	return runewidth.Truncate(s, w, "…")
}

// padRight pads a possibly styled string to a visible width.
func padRight(s string, w int) string {
	if n := w - lipgloss.Width(s); n > 0 {
		return s + strings.Repeat(" ", n)
	}
	return s
}

// styles of the menu for a dark or a light terminal background. Bubble Tea
// reduces the colors to what the menu's terminal (stderr) supports, also
// when stdout is a pipe (`$(llmenu)`).
type styles struct {
	normal, selected, dim, header, prompt, cursorBlock, marker, good, preview lipgloss.Style
}

func newStyles(dark bool) styles {
	lightDark := lipgloss.LightDark(dark)
	return styles{
		normal:      lipgloss.NewStyle(),
		selected:    lipgloss.NewStyle().Bold(true).Foreground(lightDark(lipgloss.Color("#000000"), lipgloss.Color("#ffffff"))).Background(lightDark(lipgloss.Color("#d0d7ff"), lipgloss.Color("#3b3f6b"))),
		dim:         lipgloss.NewStyle().Faint(true),
		header:      lipgloss.NewStyle().Bold(true),
		prompt:      lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("12")),
		cursorBlock: lipgloss.NewStyle().Reverse(true),
		marker:      lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("12")),
		good:        lipgloss.NewStyle().Foreground(lipgloss.Color("10")),
		preview:     lipgloss.NewStyle().PaddingLeft(2).BorderStyle(lipgloss.NormalBorder()).BorderLeft(true).BorderForeground(lipgloss.Color("8")),
	}
}

// headerRight is the project whose key pays and the key's budget, next to
// the count; no project for the main key. If it does not fit beside the
// search, the budget loses its details from the end ("resets in", the key's
// share) and then goes entirely.
func (p *picker) headerRight(count string, avail int) string {
	var spend []string
	if p.opt.Spend != "" {
		spend = strings.Split(p.opt.Spend, " · ")
	}
	var right string
	for n := len(spend); n >= 0; n-- {
		right = p.st.dim.Render(count)
		if n > 0 {
			right = p.st.dim.Render(strings.Join(spend[:n], " · ")+" · ") + right
		}
		if p.opt.Project != "" {
			right = p.st.prompt.Render("project "+p.opt.Project) + p.st.dim.Render(" · ") + right
		}
		if lipgloss.Width(right) <= avail {
			break
		}
	}
	return right
}
