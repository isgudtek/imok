package main

import (
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"unicode/utf8"

	"golang.org/x/term"
	"rsc.io/qr"
)

// reporter prints the tunnel URL, a compact QR code, and live stats.
//
// In a terminal it uses a two-column layout: the QR code and summary stay on
// the right, and the request log flows on the left. On small terminals it
// falls back to one column. When output is not a terminal, it prints one plain
// stats line only when something changed.
type reporter struct {
	w       io.Writer
	fd      int
	tty     bool
	mu      sync.Mutex
	lastSig string
	lines   int // one-column mode: number of stat lines drawn last time

	// Drawing runs in its own goroutine, so a stalled terminal never blocks
	// the tunnel read loop. Only the newest snapshot waits to be drawn.
	pendingMu sync.Mutex
	pending   *statsMsg
	wake      chan struct{}

	url, local string
	qr         qrBlock
	side       bool
	W, H       int
	leftW      int
	rightCol   int // 1-based column where the right column starts

	ask     *askMsg   // visitor request waiting for the owner's answer
	lastSm  *statsMsg // newest snapshot, so a redraw keeps the meter
	sandbox bool      // anonymous sandbox tunnel (no token)
	oneWay  bool      // one-way diode tunnel
}

const (
	minLeftW       = 52
	qrGutter       = 3
	maxRecentShown = 6
	leftFixedChars = 35 // visible chars in one log line, not counting the path
)

type qrBlock struct {
	lines  []string // ANSI styled lines (half blocks)
	width  int      // visible columns
	height int
}

// makeQR renders the text as a small QR code: one column per module and two
// module rows per text line, with a one-module white border.
func makeQR(text string) qrBlock {
	code, err := qr.Encode(text, qr.L)
	if err != nil || code.Size == 0 {
		return qrBlock{}
	}
	const quiet = 1
	n := code.Size + 2*quiet
	black := func(x, y int) bool {
		x -= quiet
		y -= quiet
		if x < 0 || y < 0 || x >= code.Size || y >= code.Size {
			return false
		}
		return code.Black(x, y)
	}
	lines := make([]string, 0, (n+1)/2)
	for y := 0; y < n; y += 2 {
		var b strings.Builder
		b.WriteString("\033[0m")
		for x := 0; x < n; x++ {
			top := black(x, y)
			bot := y+1 < n && black(x, y+1)
			switch {
			case top && bot:
				b.WriteString("\033[30;40m▀")
			case top:
				b.WriteString("\033[30;107m▀")
			case bot:
				b.WriteString("\033[97;40m▀")
			default:
				b.WriteString("\033[97;107m▀")
			}
		}
		b.WriteString("\033[0m")
		lines = append(lines, b.String())
	}
	return qrBlock{lines: lines, width: n, height: len(lines)}
}

func newReporter(w io.Writer) *reporter {
	r := &reporter{w: w, fd: -1}
	if f, ok := w.(*os.File); ok {
		r.fd = int(f.Fd())
		if fi, err := f.Stat(); err == nil && fi.Mode()&os.ModeCharDevice != 0 && term.IsTerminal(r.fd) {
			r.tty = true
		}
	}
	r.wake = make(chan struct{}, 1)
	go func() {
		for range r.wake {
			r.pendingMu.Lock()
			sm := r.pending
			r.pending = nil
			r.pendingMu.Unlock()
			if sm != nil {
				r.draw(*sm)
			}
		}
	}()
	return r
}

func (r *reporter) clearPending() {
	r.pendingMu.Lock()
	r.pending = nil
	r.pendingMu.Unlock()
}

func (r *reporter) Ready(url, local string, sandbox, oneWay bool) {
	r.clearPending()
	r.mu.Lock()
	defer r.mu.Unlock()
	r.url, r.local = url, local
	r.sandbox, r.oneWay = sandbox, oneWay
	r.lastSig = ""
	r.lines = 0
	r.ask = nil
	r.lastSm = nil
	r.qr = makeQR(url)
	if !r.tty {
		fmt.Fprintf(r.w, "\n  Tunnel ready: %s -> %s\n  Press Ctrl+C to stop.\n\n", url, local)
		return
	}

	w, h, err := term.GetSize(r.fd)
	if err != nil || w <= 0 || h <= 0 {
		w, h = 80, 24
	}
	r.W, r.H = w, h
	rightCol := w - r.qr.width // leave one column at the right edge
	leftW := rightCol - 1 - qrGutter
	r.side = r.qr.height > 0 && leftW >= minLeftW && h >= r.qr.height+6

	if r.side {
		r.rightCol = rightCol
		r.leftW = leftW
		var b strings.Builder
		b.WriteString("\033[?25l\033[2J\033[H")
		for i, l := range r.qr.lines {
			fmt.Fprintf(&b, "\033[%d;%dH%s", i+1, r.rightCol, l)
		}
		io.WriteString(r.w, b.String())
		r.drawSide(nil)
		return
	}

	fmt.Fprintf(r.w, "\n  Tunnel ready: \033[1m%s\033[0m -> %s\n", url, local)
	fmt.Fprintf(r.w, "  Press Ctrl+C to stop.\n\n")
	for _, l := range r.qr.lines {
		fmt.Fprintf(r.w, "  %s\n", l)
	}
	fmt.Fprintln(r.w)
}

// Stop shows the cursor again and moves below the two-column layout.
func (r *reporter) Stop() {
	if r == nil {
		return
	}
	r.clearPending()
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.tty && r.side {
		io.WriteString(r.w, "\033[?25h\n")
		r.side = false
	}
}

func statsHead(sm statsMsg) string {
	head := fmt.Sprintf("req %d  active %d  2xx %d  3xx %d  4xx %d  5xx %d  down %s  up %s",
		sm.Total, sm.Active, sm.S2xx, sm.S3xx, sm.S4xx, sm.S5xx, fmtBytes(sm.Down), fmtBytes(sm.Up))
	if sm.OneWay {
		head += "  diode one-way"
	}
	if sm.Sandbox {
		head += "  sandbox mode (15m / 50 req)"
	}
	if m := meterLine(sm); m != "" {
		head += "  " + m
	}
	if c := capsLine(sm); c != "" {
		head += "  " + c
	}
	return head
}

// sandboxLine is the banner for anonymous tunnels (no token).
func sandboxLine() string {
	return "sandbox mode (15m / 50 req) · set IMOK_TOKEN for custom names and higher limits"
}

// accessName is the short access mode shown in the terminal.
func accessName(sm statsMsg) string {
	if sm.Access == "ask" {
		return "ask-first"
	}
	return "open"
}

// meterLine shows credits spent against the budget, when the tunnel is priced.
func meterLine(sm statsMsg) string {
	switch {
	case sm.Price > 0 && sm.Budget > 0:
		return fmt.Sprintf("meter %d/%d cr @%d", sm.Spent, sm.Budget, sm.Price)
	case sm.Price > 0:
		return fmt.Sprintf("meter %d cr @%d", sm.Spent, sm.Price)
	case sm.Budget > 0:
		return fmt.Sprintf("meter %d/%d cr", sm.Spent, sm.Budget)
	}
	return ""
}

// capsLine shows request and traffic caps when the owner set them.
func capsLine(sm statsMsg) string {
	var parts []string
	if sm.MaxRequests > 0 {
		parts = append(parts, fmt.Sprintf("req %d/%d", sm.Allowed, sm.MaxRequests))
	}
	if sm.MaxBytes > 0 {
		parts = append(parts, fmt.Sprintf("%s/%s", fmtBytes(sm.Down), fmtBytes(sm.MaxBytes)))
	}
	return strings.Join(parts, " · ")
}

// askPrompt is the one-line question shown while a visitor waits for the
// owner's answer in the terminal.
func askPrompt(q *askMsg) string {
	s := fmt.Sprintf("ASK %s %s", q.Method, q.Path)
	if q.IP != "" {
		s += " from " + q.IP
	}
	if q.Price > 0 {
		s += fmt.Sprintf(" · %d cr", q.Price)
	}
	return s + " — y+Enter allow · a always · n deny"
}

// SetAsk shows or clears the pending visitor request. It redraws at once so
// the owner sees the question between stats ticks.
func (r *reporter) SetAsk(q *askMsg) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ask = q
	if !r.tty {
		if q != nil {
			fmt.Fprintf(r.w, "  %s\n", askPrompt(q))
		}
		return
	}
	if r.side {
		r.drawSide(r.lastSm)
		return
	}
	sm := statsMsg{}
	if r.lastSm != nil {
		sm = *r.lastSm
	}
	r.drawOneColumn(sm)
}

// Stats queues a snapshot for the drawing goroutine. It never blocks the
// caller, which is the WebSocket read loop.
func (r *reporter) Stats(sm statsMsg) {
	sm.Recent = append([]reqLog(nil), sm.Recent...)
	r.pendingMu.Lock()
	r.pending = &sm
	r.pendingMu.Unlock()
	select {
	case r.wake <- struct{}{}:
	default:
	}
}

func (r *reporter) draw(sm statsMsg) {
	r.mu.Lock()
	defer r.mu.Unlock()
	cp := sm
	r.lastSm = &cp
	if !r.tty {
		head := statsHead(sm)
		if head == r.lastSig {
			return
		}
		r.lastSig = head
		fmt.Fprintln(r.w, "  "+head)
		return
	}
	if r.side {
		r.drawSide(&sm)
		return
	}
	r.drawOneColumn(sm)
}

func (r *reporter) planText(sm *statsMsg) string {
	if sm != nil && sm.ExpiresIn > 0 {
		return fmt.Sprintf("free plan: %s left", fmtClock(sm.ExpiresIn))
	}
	return ""
}

// drawSide redraws both columns. The QR block is static, so it is drawn once
// in Ready and is never touched again. Caller holds r.mu.
func (r *reporter) drawSide(sm *statsMsg) {
	logRows := r.H - 4
	if r.sandbox {
		logRows--
	}
	if logRows < 1 {
		logRows = 1
	}

	var left []string
	left = append(left, "imok  "+r.url)
	left = append(left, "to    "+r.local)
	plan := "Ctrl+C to stop"
	if p := r.planText(sm); p != "" {
		plan = p + " · Ctrl+C to stop"
	}
	left = append(left, plan)
	if r.sandbox {
		left = append(left, sandboxLine())
	}
	if r.ask != nil {
		left = append(left, askPrompt(r.ask))
	} else {
		left = append(left, "")
	}

	logStart := len(left) // rows already used above the log area
	logLines := []string{}
	if sm != nil {
		recent := sm.Recent
		if len(recent) > logRows {
			recent = recent[len(recent)-logRows:]
		}
		for _, e := range recent {
			logLines = append(logLines, r.logLine(e))
		}
	}
	for len(left) < r.H {
		left = append(left, "")
	}
	for i, l := range logLines {
		row := r.H - len(logLines) + i
		if row < logStart {
			continue
		}
		left[row] = l
	}

	var right []string
	if sm != nil {
		right = []string{
			fmt.Sprintf("req %d  active %d", sm.Total, sm.Active),
			fmt.Sprintf("2xx %d  3xx %d", sm.S2xx, sm.S3xx),
			fmt.Sprintf("4xx %d  5xx %d", sm.S4xx, sm.S5xx),
			fmt.Sprintf("down %s  up %s", fmtBytes(sm.Down), fmtBytes(sm.Up)),
		}
		right = append(right, "mode "+accessName(*sm))
		if sm.OneWay || r.oneWay {
			right = append(right, "diode one-way")
		}
		if m := meterLine(*sm); m != "" {
			right = append(right, m)
		}
		if c := capsLine(*sm); c != "" {
			right = append(right, c)
		}
		for i := range right {
			right[i] = truncPlain(right[i], r.qr.width)
		}
	}

	sig := strings.Join(left, "\n") + "\x00" + strings.Join(right, "\n")
	if sig == r.lastSig {
		return
	}
	r.lastSig = sig

	var b strings.Builder
	for i, l := range left {
		l = truncVis(l, r.leftW)
		l = padRight(l, r.leftW)
		fmt.Fprintf(&b, "\033[%d;1H%s", i+1, l)
	}
	for i, l := range right {
		row := r.qr.height + 2 + i
		fmt.Fprintf(&b, "\033[%d;%dH%s\033[K", row, r.rightCol, l)
	}
	io.WriteString(r.w, b.String())
}

// drawOneColumn is the fallback for small terminals. Caller holds r.mu.
func (r *reporter) drawOneColumn(sm statsMsg) {
	lines := []string{"  " + statsHead(sm)}
	if p := r.planText(&sm); p != "" {
		lines = append(lines, "  "+p+" · Ctrl+C to stop")
	}
	if r.sandbox || sm.Sandbox {
		lines = append(lines, "  "+sandboxLine())
	}
	if r.ask != nil {
		lines = append(lines, "  "+askPrompt(r.ask))
	}
	recent := sm.Recent
	if len(recent) > maxRecentShown {
		recent = recent[len(recent)-maxRecentShown:]
	}
	for i := len(recent) - 1; i >= 0; i-- {
		e := recent[i]
		path := e.Path
		if len(path) > 32 {
			path = path[:29] + "..."
		}
		lines = append(lines, fmt.Sprintf("  %s  %-6s %-32s %s  %8s  %s",
			e.Time.Local().Format("15:04:05"), e.Method, path, colorStatus(e.Status), fmtBytes(e.Bytes), fmtMs(e.Ms)))
	}

	sig := strings.Join(lines, "\n")
	if sig == r.lastSig {
		return
	}
	r.lastSig = sig
	var b strings.Builder
	if r.lines > 0 {
		fmt.Fprintf(&b, "\033[%dA", r.lines)
	}
	for _, l := range lines {
		b.WriteString("\033[2K")
		b.WriteString(l)
		b.WriteByte('\n')
	}
	b.WriteString("\033[J")
	r.lines = len(lines)
	io.WriteString(r.w, b.String())
}

func (r *reporter) logLine(e reqLog) string {
	method := e.Method
	if len(method) > 5 {
		method = method[:5]
	}
	pathW := r.leftW - leftFixedChars
	if pathW < 8 {
		pathW = 8
	}
	path := e.Path
	if len(path) > pathW {
		if pathW > 2 {
			path = path[:pathW-2] + ".."
		} else {
			path = path[:pathW]
		}
	}
	return fmt.Sprintf("%s  %-5s %s %s %7s %s",
		e.Time.Local().Format("15:04:05"), method, padRight(path, pathW), colorStatus(e.Status), fmtBytes(e.Bytes), fmtMs(e.Ms))
}

func fmtMs(ms int64) string {
	if ms < 1000 {
		return fmt.Sprintf("%4dms", ms)
	}
	sec := float64(ms) / 1000
	if sec < 100 {
		return fmt.Sprintf("%5.1fs", sec)
	}
	return fmt.Sprintf("%5.0fs", sec)
}

func fmtClock(sec int64) string {
	if sec < 0 {
		sec = 0
	}
	h := sec / 3600
	m := (sec % 3600) / 60
	s := sec % 60
	if h > 0 {
		return fmt.Sprintf("%d:%02d:%02d", h, m, s)
	}
	return fmt.Sprintf("%02d:%02d", m, s)
}

func colorStatus(code int) string {
	c := "\033[36m"
	switch {
	case code >= 500:
		c = "\033[31m"
	case code >= 400:
		c = "\033[33m"
	case code >= 200 && code < 300:
		c = "\033[32m"
	}
	return fmt.Sprintf("%s%d\033[0m", c, code)
}

func fmtBytes(n int64) string {
	if n < 1024 {
		return fmt.Sprintf("%d B", n)
	}
	units := []string{"KB", "MB", "GB", "TB"}
	v := float64(n)
	for _, u := range units {
		v /= 1024
		if v < 1024 {
			if v < 10 {
				return fmt.Sprintf("%.1f %s", v, u)
			}
			return fmt.Sprintf("%.0f %s", v, u)
		}
	}
	return fmt.Sprintf("%.1f PB", v/1024)
}

// visLen counts the visible characters of s, ignoring ANSI escape sequences.
func visLen(s string) int {
	n := 0
	for i := 0; i < len(s); {
		if s[i] == 0x1b && i+1 < len(s) && s[i+1] == '[' {
			j := i + 2
			for j < len(s) && !(s[j] >= '@' && s[j] <= '~') {
				j++
			}
			i = j + 1
			continue
		}
		_, size := utf8.DecodeRuneInString(s[i:])
		n++
		i += size
	}
	return n
}

// truncVis cuts s to at most w visible characters and keeps ANSI sequences.
func truncVis(s string, w int) string {
	if visLen(s) <= w {
		return s
	}
	var b strings.Builder
	n := 0
	for i := 0; i < len(s); {
		if s[i] == 0x1b && i+1 < len(s) && s[i+1] == '[' {
			j := i + 2
			for j < len(s) && !(s[j] >= '@' && s[j] <= '~') {
				j++
			}
			b.WriteString(s[i : j+1])
			i = j + 1
			continue
		}
		_, size := utf8.DecodeRuneInString(s[i:])
		if n+1 > w {
			break
		}
		b.WriteString(s[i : i+size])
		n++
		i += size
	}
	b.WriteString("\033[0m")
	return b.String()
}

func truncPlain(s string, w int) string {
	if utf8.RuneCountInString(s) <= w {
		return s
	}
	r := []rune(s)
	if w <= 0 {
		return ""
	}
	return string(r[:w])
}

func padRight(s string, w int) string {
	if n := visLen(s); n < w {
		return s + strings.Repeat(" ", w-n)
	}
	return s
}
