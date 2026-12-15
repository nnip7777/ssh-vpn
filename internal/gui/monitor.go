package gui

import (
	"fmt"
	"hash/fnv"
	"image/color"
	"time"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/canvas"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/widget"

	"github.com/nnip7777/ssh-vpn/internal/channel"
)

const sparklineLen = 40

type monitorUI struct {
	readBar       *widget.ProgressBar
	writeBar      *widget.ProgressBar
	readLabel     *canvas.Text
	writeLabel    *canvas.Text
	channelList   *fyne.Container
	sparkLine     *SparkLine
	sparkLabel    *canvas.Text
	statsLabel    *canvas.Text
	throttleLabel *canvas.Text
	encLabel      *canvas.Text
	prevTotal     uint64
	prevTime      time.Time
	sparkData     [sparklineLen]float64
	sparkIdx      int
	prevErr       map[string]uint64 // per-channel error counters → problem coloring
	prevProblem   map[string]string // label → reason of last red state (edge logging)
}

// portSnapshot aggregates one transport (one port): the monitor draws ONE
// gauge per port — "8R/4W" style counts live per port, colored red while
// that port misbehaves.
type portSnapshot struct {
	label      string // "SSH:2223" / "TLS:8443"
	role       string // "R" or "W" — this port's single channel type
	num        int    // sequential number in its column: R1..Rn / W1..Wm
	alive      bool
	connecting bool // planned in config, not dialed yet — neutral, not red
	problem    bool // errors/throttle/down/rebuild → gauge red
	readN      int
	writeN     int
	bytesIn    uint64
	bytesOut   uint64
	errors     uint64
	createdAt  time.Time // oldest channel ≈ connection lifetime
	reason     string    // WHY the gauge is red (logged on transition)
}

func (a *App) createMonitorTab() fyne.CanvasObject {
	m := &monitorUI{
		readBar:       widget.NewProgressBar(),
		writeBar:      widget.NewProgressBar(),
		readLabel:     canvas.NewText("READ 0%", neonCyan),
		writeLabel:    canvas.NewText("WRITE 0%", neonMagenta),
		channelList:   container.NewVBox(),
		sparkLine:     NewSparkLine(neonCyan, sparklineLen),
		sparkLabel:    canvas.NewText("0 B/s", neonGreen),
		statsLabel:    canvas.NewText("ERR:0  RETR:0  DROP_IN:0  DROP_OUT:0", neonGreen),
		throttleLabel: canvas.NewText("THROTTLE: NONE", neonGreen),
		encLabel:      canvas.NewText("", neonGreen),
		prevTime:      time.Now(),
		prevErr:       make(map[string]uint64),
		prevProblem:   make(map[string]string),
	}

	a.monUI = m
	m.readLabel.TextSize = 10
	m.writeLabel.TextSize = 10
	m.readLabel.TextStyle = fyne.TextStyle{Bold: true}
	m.writeLabel.TextStyle = fyne.TextStyle{Bold: true}
	m.sparkLabel.TextSize = 12
	m.sparkLabel.TextStyle = fyne.TextStyle{Bold: true}
	m.statsLabel.TextSize = 11
	m.statsLabel.TextStyle = fyne.TextStyle{Bold: true, Monospace: true}
	m.throttleLabel.TextSize = 11
	m.throttleLabel.TextStyle = fyne.TextStyle{Bold: true, Monospace: true}
	// Encryption banner: big, top of monitor — impossible to miss.
	m.encLabel.TextSize = 18
	m.encLabel.TextStyle = fyne.TextStyle{Bold: true}
	{
		enc := a.config.Security.Encryption
		switch enc {
		case "", "none":
			m.encLabel.Text = "⚠ ШИФРОВАНИЕ ВЫКЛ"
			m.encLabel.Color = dangerRed
		default:
			m.encLabel.Text = "🔐 " + enc
			m.encLabel.Color = neonGreen
		}
	}

	barRow := container.NewGridWithColumns(2,
		container.NewHBox(m.readLabel, m.readBar),
		container.NewHBox(m.writeLabel, m.writeBar),
	)

	// Explicit column headers: LEFT = read channels, RIGHT = write channels
	// (not SSH vs TLS — each column mixes both protocols).
	colRead := canvas.NewText("◀ ЧТЕНИЕ (R)", neonCyan)
	colRead.TextSize = 12
	colRead.TextStyle = fyne.TextStyle{Bold: true}
	colWrite := canvas.NewText("ЗАПИСЬ (W) ▶", neonMagenta)
	colWrite.TextSize = 12
	colWrite.TextStyle = fyne.TextStyle{Bold: true}
	colHeader := container.NewGridWithColumns(2, colRead, colWrite)

	sparkRow := container.NewBorder(nil, nil, m.sparkLabel, nil, m.sparkLine)

	go a.monitorLoop(m)

	return container.NewBorder(
		container.NewVBox(m.encLabel, barRow, sparkRow, m.statsLabel, m.throttleLabel, colHeader),
		nil, nil, nil,
		m.channelList,
	)
}

func (a *App) monitorLoop(m *monitorUI) {
	// Runs for the app lifetime — survives Disconnect→Connect (stopping it
	// on client-stop left the gauge frozen after reconnect). refreshMonitor
	// already handles c==nil / not connected by zeroing the bars.
	ticker := time.NewTicker(1 * time.Second)
	defer ticker.Stop()
	for range ticker.C {
		a.refreshMonitor(m)
	}
}

func (a *App) refreshMonitor(m *monitorUI) {
	c := a.client
	if c == nil || !c.IsConnected() {
		m.readBar.SetValue(0)
		m.writeBar.SetValue(0)
		m.readLabel.Text = "READ 0%"
		m.readLabel.Refresh()
		m.writeLabel.Text = "WRITE 0%"
		m.writeLabel.Refresh()
		m.sparkLabel.Text = "0 B/s"
		m.sparkLabel.Refresh()
		m.statsLabel.Text = ""
		m.statsLabel.Refresh()
		m.throttleLabel.Text = "THROTTLE: NONE"
		m.throttleLabel.Color = neonGreen
		m.throttleLabel.Refresh()
		// keep encryption banner accurate even when disconnected
		{
			enc := a.config.Security.Encryption
			if enc == "" || enc == "none" {
				m.encLabel.Text = "⚠ ШИФРОВАНИЕ ВЫКЛ"
				m.encLabel.Color = dangerRed
			} else {
				m.encLabel.Text = "🔐 " + enc
				m.encLabel.Color = neonGreen
			}
			m.encLabel.Refresh()
		}
		m.channelList.Objects = nil
		m.channelList.Refresh()
		if a.monTotalIn != nil {
			a.monTotalIn.Text = "0 B"
			a.monTotalIn.Refresh()
		}
		if a.monTotalOut != nil {
			a.monTotalOut.Text = "0 B"
			a.monTotalOut.Refresh()
		}
		if a.monChannels != nil {
			a.monChannels.Text = "R0 / W0"
			a.monChannels.Refresh()
		}
		return
	}

	stats := c.GetStats()
	if connected, _ := stats["connected"].(bool); !connected {
		return
	}

	// Per-channel aggregates + stable port list from transports (a port
	// mid-rebuild shows red instead of vanishing from the list).
	infos := c.ChannelInfo()
	transports := c.Transports()

	var tIn, tOut uint64
	var totalErrors, totalRetransmits uint64
	nextPrevErr := make(map[string]uint64, len(infos))
	byLabel := map[string]*portSnapshot{}
	errDelta := map[string]uint64{}
	throttleBad := map[string]bool{}
	throttleReason := map[string]string{}

	for _, info := range infos {
		st := info.Stats
		tIn += st.BytesRecv
		tOut += st.BytesSent
		totalErrors += st.Errors
		totalRetransmits += st.Retransmits
		if prev, had := m.prevErr[info.Key]; had && st.Errors > prev {
			errDelta[info.Label] += st.Errors - prev
		}
		nextPrevErr[info.Key] = st.Errors

		ps, ok := byLabel[info.Label]
		if !ok {
			ps = &portSnapshot{label: info.Label}
			byLabel[info.Label] = ps
		}
		if info.ChType == channel.ChannelRead {
			ps.readN++
		} else {
			ps.writeN++
		}
		ps.bytesIn += st.BytesRecv
		ps.bytesOut += st.BytesSent
		ps.errors += st.Errors
		if !info.CreatedAt.IsZero() && (ps.createdAt.IsZero() || info.CreatedAt.Before(ps.createdAt)) {
			ps.createdAt = info.CreatedAt
		}
	}
	m.prevErr = nextPrevErr

	if a.throttle != nil && len(infos) > 0 {
		for _, info := range infos {
			st := info.Stats
			events := a.throttle.Analyze(channelKeyHash(info.Key),
				st.BytesSent, st.BytesRecv, st.Errors, st.Latency)
			for _, e := range events {
				a.LogWarn("THROTTLE", fmt.Sprintf("CH#%d", e.ChannelID),
					fmt.Sprintf("[%s] %s (%.0f→%.0f B/s)", e.Level, e.Reason, e.Before, e.After))
			}
			if len(events) > 0 {
				throttleBad[info.Label] = true
				e := events[len(events)-1]
				throttleReason[info.Label] = fmt.Sprintf("%s: %s", e.Level, e.Reason)
			}
		}
		overall := a.throttle.GetOverallLevel()
		if overall > ThrottleNone {
			m.throttleLabel.Text = fmt.Sprintf("THROTTLE: %s", overall)
			m.throttleLabel.Color = dangerRed
		} else {
			m.throttleLabel.Text = "THROTTLE: NONE"
			m.throttleLabel.Color = neonGreen
		}
		m.throttleLabel.Refresh()
	}

	// Rows: one per transport (stable), split by role into two columns —
	// READ on the left, WRITE on the right.
	var readRows, writeRows []portSnapshot
	for _, tr := range transports {
		pg := portSnapshot{label: tr.Label, role: tr.Role, alive: tr.Alive}
		if src, ok := byLabel[tr.Label]; ok && src != nil {
			copied := *src
			copied.label = tr.Label
			copied.role = tr.Role
			copied.alive = tr.Alive
			pg = copied
		}
		switch {
		case tr.Connecting && !tr.Alive:
			pg.connecting = true // startup / async dial — wait, not an error
		case !tr.Alive:
			pg.problem = true
			pg.reason = "соединение оборвано (transport down)"
		case pg.readN+pg.writeN == 0:
			pg.problem = true
			pg.reason = "пересборка: канал ещё не открыт"
		case errDelta[tr.Label] > 0:
			pg.problem = true
			pg.reason = fmt.Sprintf("новые ошибки канала: +%d", errDelta[tr.Label])
		case throttleBad[tr.Label]:
			pg.problem = true
			pg.reason = "throttle → " + throttleReason[tr.Label]
		}
		if pg.problem && m.prevProblem[tr.Label] == "" {
			// Edge: log WHY the port turned red (once, not every tick).
			a.LogWarn("MONITOR", tr.Label, "покраснел: "+pg.reason)
		} else if !pg.problem && m.prevProblem[tr.Label] != "" {
			a.LogInfo("MONITOR", tr.Label, "восстановлен ✓")
		}
		if tr.Role == "W" {
			pg.num = len(writeRows) + 1
			writeRows = append(writeRows, pg)
		} else {
			pg.num = len(readRows) + 1
			readRows = append(readRows, pg)
		}
	}
	// remember edges for the next tick (drop vanished transports)
	nextProblem := make(map[string]string, len(transports))
	for _, tr := range transports {
		if pg := findPort(readRows, writeRows, tr.Label); pg != nil && pg.problem {
			nextProblem[tr.Label] = pg.reason
		}
	}
	m.prevProblem = nextProblem

	if a.monChannels != nil {
		totalR, totalW := 0, 0
		for _, ps := range readRows {
			totalR += ps.readN
		}
		for _, ps := range writeRows {
			totalW += ps.writeN
		}
		a.monChannels.Text = fmt.Sprintf("%d ports · R%d / W%d", len(transports), totalR, totalW)
		a.monChannels.Refresh()
	}

	now := time.Now()
	elapsed := now.Sub(m.prevTime).Seconds()
	if elapsed < 0.5 {
		elapsed = 1.0
	}
	currentTotal := tIn + tOut
	var delta uint64
	if currentTotal >= m.prevTotal {
		delta = currentTotal - m.prevTotal
	}
	throughput := float64(delta) / elapsed
	m.prevTotal = currentTotal
	m.prevTime = now

	idx := m.sparkIdx % sparklineLen
	m.sparkData[idx] = throughput
	m.sparkIdx++

	var maxSpark float64
	for _, v := range m.sparkData {
		if v > maxSpark {
			maxSpark = v
		}
	}

	isWarn := false
	if a.throttle != nil {
		isWarn = a.throttle.GetOverallLevel() > ThrottleNone
	}
	m.sparkLine.PushWithWarning(throughput, isWarn)
	m.sparkLine.SetMax(maxSpark)

	m.sparkLabel.Text = fmtThroughput(throughput)
	m.sparkLabel.Refresh()

	dropIn, _ := stats["dropped_in"].(uint64)
	dropOut, _ := stats["dropped_out"].(uint64)
	dropQ, _ := stats["dropped_queue"].(uint64)
	dropT, _ := stats["dropped_tun"].(uint64)
	// DROP_Q = download queue overflow (drain slow); DROP_TUN = TUN write
	// failures after retries; DROP_OUT = channel write errors (upload).
	m.statsLabel.Text = fmt.Sprintf("ERR:%d RETR:%d DROP_IN:%d DROP_OUT:%d DROP_Q:%d DROP_TUN:%d",
		totalErrors, totalRetransmits, dropIn, dropOut, dropQ, dropT)
	m.statsLabel.Refresh()

	if a.monTotalIn != nil {
		a.monTotalIn.Text = fmtBytes(tIn)
		a.monTotalIn.Refresh()
	}
	if a.monTotalOut != nil {
		a.monTotalOut.Text = fmtBytes(tOut)
		a.monTotalOut.Refresh()
	}

	var readLoad, writeLoad float64
	for _, ps := range readRows {
		readLoad += float64(ps.bytesIn)
	}
	for _, ps := range writeRows {
		writeLoad += float64(ps.bytesOut)
	}
	totalAll := readLoad + writeLoad
	if totalAll > 0 {
		rPct := readLoad / totalAll
		wPct := writeLoad / totalAll
		m.readBar.SetValue(rPct)
		m.writeBar.SetValue(wPct)
		m.readLabel.Text = fmt.Sprintf("READ %.0f%%", rPct*100)
		m.readLabel.Refresh()
		m.writeLabel.Text = fmt.Sprintf("WRITE %.0f%%", wPct*100)
		m.writeLabel.Refresh()
	} else {
		m.readBar.SetValue(0)
		m.writeBar.SetValue(0)
	}

	m.channelList.Objects = nil
	rows := len(readRows)
	if len(writeRows) > rows {
		rows = len(writeRows)
	}
	for i := 0; i < rows; i++ {
		var left, right fyne.CanvasObject
		if i < len(readRows) {
			left = a.makeGaugeRow(readRows[i], uint64(totalAll))
		} else {
			left = canvas.NewText("", nil)
		}
		if i < len(writeRows) {
			right = a.makeGaugeRow(writeRows[i], uint64(totalAll))
		} else {
			right = canvas.NewText("", nil)
		}
		m.channelList.Objects = append(m.channelList.Objects,
			container.NewGridWithColumns(2, left, right))
	}
	m.channelList.Refresh()
}

func fmtThroughput(bps float64) string {
	const (
		KB = 1024
		MB = KB * 1024
		GB = MB * 1024
	)
	switch {
	case bps >= GB:
		return fmt.Sprintf("%.1f GB/s", bps/float64(GB))
	case bps >= MB:
		return fmt.Sprintf("%.1f MB/s", bps/float64(MB))
	case bps >= KB:
		return fmt.Sprintf("%.1f KB/s", bps/float64(KB))
	default:
		return fmt.Sprintf("%.0f B/s", bps)
	}
}

func (a *App) makeGaugeRow(p portSnapshot, totalAll uint64) fyne.CanvasObject {
	// Accent = channel type (R cyan / W magenta); RED = problem on THIS port
	// (errors, throttle hit, transport down, or mid-rebuild).
	accent := neonCyan
	if p.role == "W" {
		accent = neonMagenta
	}
	if p.problem {
		accent = dangerRed
	}

	var util float64
	if totalAll > 0 {
		util = float64(p.bytesIn+p.bytesOut) / float64(totalAll) * 100
	}
	// Big gauge; fill = current utilization share.
	bar := NewColoredBar(util/100, accent)

	fs := float32(11)
	if a.config != nil && a.config.Client.MonitorFontSize >= 9 && a.config.Client.MonitorFontSize <= 24 {
		fs = float32(a.config.Client.MonitorFontSize)
	}
	labelText := canvas.NewText(p.label, accent)
	labelText.TextSize = fs + 1
	labelText.TextStyle = fyne.TextStyle{Bold: true, Monospace: true}

	dir := "R"
	traffic := fmt.Sprintf("IN:%s", fmtBytes(p.bytesIn))
	if p.role == "W" {
		dir = "W"
		traffic = fmt.Sprintf("OUT:%s", fmtBytes(p.bytesOut))
	}
	// Sequential number within its column: R1..Rn / W1..Wm (not the
	// per-port channel count, which is always1 under the1:1 plan).
	meta := fmt.Sprintf("%s%d", dir, p.num)
	switch {
	case p.connecting:
		meta += " · connect…"
	case !p.alive:
		meta += " · DOWN"
	case p.readN+p.writeN == 0:
		meta += " · rebuild…"
	}
	if p.errors > 0 {
		meta += fmt.Sprintf(" · E:%d", p.errors)
	}
	if !p.createdAt.IsZero() {
		meta += fmt.Sprintf(" · ⌁%s", fmtDur(time.Since(p.createdAt)))
	}
	meta += " · " + traffic
	metaText := canvas.NewText(meta, textGrey)
	metaText.TextSize = fs // configurable via Settings → monitor_font_size

	// gauge on top, caption UNDER it
	return container.NewVBox(bar, container.NewHBox(labelText, metaText))
}

func findPort(read, write []portSnapshot, label string) *portSnapshot {
	for i := range read {
		if read[i].label == label {
			return &read[i]
		}
	}
	for i := range write {
		if write[i].label == label {
			return &write[i]
		}
	}
	return nil
}

// channelKeyHash maps the unique channel key onto the throttle detector's
// uint16 id space (channels are keyed by label|type|id now, not plain id).
func channelKeyHash(key string) uint16 {
	h := fnv.New32a()
	h.Write([]byte(key))
	return uint16(h.Sum32())
}

// coloredBar is a per-instance colored progress bar (fyne's ProgressBar has
// no color API) — the monitor paints individual gauges red on problems.
type coloredBar struct {
	widget.BaseWidget
	value    float64
	barColor color.Color
}

func NewColoredBar(value float64, c color.Color) *coloredBar {
	b := &coloredBar{value: value, barColor: c}
	b.ExtendBaseWidget(b)
	return b
}

func (b *coloredBar) SetValue(v float64) {
	if v < 0 {
		v = 0
	}
	if v > 1 {
		v = 1
	}
	if v == b.value {
		return
	}
	b.value = v
	b.Refresh()
}

func (b *coloredBar) SetColor(c color.Color) {
	if c == b.barColor {
		return
	}
	b.barColor = c
	b.Refresh()
}

type coloredBarRenderer struct {
	bar *coloredBar
	bg  *canvas.Rectangle
	fg  *canvas.Rectangle
}

func (r *coloredBarRenderer) MinSize() fyne.Size { return fyne.NewSize(120, 18) }

func (r *coloredBarRenderer) Layout(size fyne.Size) {
	r.bg.Resize(size)
	r.fg.Resize(fyne.NewSize(size.Width*float32(r.bar.value), size.Height))
}

func (r *coloredBarRenderer) Refresh() {
	r.fg.FillColor = r.bar.barColor
	size := r.bar.Size()
	r.fg.Resize(fyne.NewSize(size.Width*float32(r.bar.value), size.Height))
	canvas.Refresh(r.bar)
}

func (r *coloredBarRenderer) Objects() []fyne.CanvasObject {
	return []fyne.CanvasObject{r.bg, r.fg}
}

func (r *coloredBarRenderer) Destroy() {}

func (b *coloredBar) CreateRenderer() fyne.WidgetRenderer {
	bg := canvas.NewRectangle(color.NRGBA{R: 25, G: 28, B: 40, A: 255})
	fg := canvas.NewRectangle(b.barColor)
	return &coloredBarRenderer{bar: b, bg: bg, fg: fg}
}

func fmtDur(d time.Duration) string {
	if d < time.Minute {
		return fmt.Sprintf("%.0fs", d.Seconds())
	}
	if d < time.Hour {
		return fmt.Sprintf("%dm %ds", int(d.Minutes()), int(d.Seconds())%60)
	}
	return fmt.Sprintf("%dh %dm", int(d.Hours()), int(d.Minutes())%60)
}

func fmtBytes(b uint64) string {
	const (
		KB = 1024
		MB = KB * 1024
		GB = MB * 1024
	)
	switch {
	case b >= GB:
		return fmt.Sprintf("%.1fGB", float64(b)/float64(GB))
	case b >= MB:
		return fmt.Sprintf("%.1fMB", float64(b)/float64(MB))
	case b >= KB:
		return fmt.Sprintf("%.1fKB", float64(b)/float64(KB))
	default:
		return fmt.Sprintf("%dB", b)
	}
}
