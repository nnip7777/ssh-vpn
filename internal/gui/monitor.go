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
	prevTotal     uint64
	prevTime      time.Time
	sparkData     [sparklineLen]float64
	sparkIdx      int
	prevErr       map[string]uint64 // per-channel error counters → problem coloring
}

// portSnapshot aggregates one transport (one port): the monitor draws ONE
// gauge per port — "8R/4W" style counts live per port, colored red while
// that port misbehaves.
type portSnapshot struct {
	label     string // "SSH:2223" / "TLS:8443"
	tls       bool
	problem   bool // any channel on this port got new errors this tick
	readN     int
	writeN    int
	bytesIn   uint64
	bytesOut  uint64
	errors    uint64
	createdAt time.Time // oldest channel ≈ connection lifetime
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
		prevTime:      time.Now(),
		prevErr:       make(map[string]uint64),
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

	barRow := container.NewGridWithColumns(2,
		container.NewHBox(m.readLabel, m.readBar),
		container.NewHBox(m.writeLabel, m.writeBar),
	)

	sparkRow := container.NewBorder(nil, nil, m.sparkLabel, nil, m.sparkLine)

	go a.monitorLoop(m)

	return container.NewBorder(
		container.NewVBox(barRow, sparkRow, m.statsLabel, m.throttleLabel),
		nil, nil, nil,
		m.channelList,
	)
}

func (a *App) monitorLoop(m *monitorUI) {
	ticker := time.NewTicker(1 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-a.monStopCh:
			return
		case <-ticker.C:
			a.refreshMonitor(m)
		}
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

	// Per-channel view across ALL transports (plain SSH + TLS), grouped
	// into ONE row/gauge per port.
	infos := c.ChannelInfo()

	var tIn, tOut uint64
	var totalErrors, totalRetransmits uint64
	nextPrevErr := make(map[string]uint64, len(infos))
	var ports []portSnapshot
	portIdx := map[string]int{}

	for _, info := range infos {
		st := info.Stats
		tIn += st.BytesRecv
		tOut += st.BytesSent
		totalErrors += st.Errors
		totalRetransmits += st.Retransmits
		problem := false
		if prev, had := m.prevErr[info.Key]; had && st.Errors > prev {
			problem = true // this channel alone is misbehaving
		}
		nextPrevErr[info.Key] = st.Errors

		idx, ok := portIdx[info.Label]
		if !ok {
			idx = len(ports)
			portIdx[info.Label] = idx
			ports = append(ports, portSnapshot{
				label: info.Label,
				tls:   len(info.Label) >= 4 && info.Label[:4] == "TLS:",
			})
		}
		ps := &ports[idx]
		if info.ChType == channel.ChannelRead {
			ps.readN++
		} else {
			ps.writeN++
		}
		ps.bytesIn += st.BytesRecv
		ps.bytesOut += st.BytesSent
		ps.errors += st.Errors
		if problem {
			ps.problem = true
		}
		if !info.CreatedAt.IsZero() && (ps.createdAt.IsZero() || info.CreatedAt.Before(ps.createdAt)) {
			ps.createdAt = info.CreatedAt
		}
	}
	m.prevErr = nextPrevErr

	if a.monChannels != nil {
		totalR, totalW := 0, 0
		for _, ps := range ports {
			totalR += ps.readN
			totalW += ps.writeN
		}
		a.monChannels.Text = fmt.Sprintf("%d ports · R%d / W%d", len(ports), totalR, totalW)
		a.monChannels.Refresh()
	}

	if a.throttle != nil && len(infos) > 0 {
		for _, info := range infos {
			st := info.Stats
			events := a.throttle.Analyze(channelKeyHash(info.Key),
				st.BytesSent, st.BytesRecv, st.Errors, st.Latency)
			for _, e := range events {
				a.LogWarn("THROTTLE", fmt.Sprintf("CH#%d", e.ChannelID),
					fmt.Sprintf("[%s] %s (%.0f→%.0f B/s)", e.Level, e.Reason, e.Before, e.After))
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
	m.statsLabel.Text = fmt.Sprintf("ERR:%d  RETR:%d  DROP_IN:%d  DROP_OUT:%d",
		totalErrors, totalRetransmits, dropIn, dropOut)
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
	for _, ps := range ports {
		readLoad += float64(ps.bytesIn)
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
	for _, ps := range ports {
		m.channelList.Objects = append(m.channelList.Objects,
			a.makePortRow(ps, uint64(totalAll)))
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

func (a *App) makePortRow(p portSnapshot, totalAll uint64) fyne.CanvasObject {
	// Accent = transport type (SSH cyan / TLS magenta); RED while this port
	// misbehaves (new errors) — back to accent when the problem goes away.
	accent := neonCyan
	if p.tls {
		accent = neonMagenta
	}
	if p.problem {
		accent = dangerRed
	}

	var util float64
	if totalAll > 0 {
		util = float64(p.bytesIn+p.bytesOut) / float64(totalAll) * 100
	}
	bar := NewColoredBar(util/100, accent)

	labelText := canvas.NewText(p.label, accent)
	labelText.TextSize = 11
	labelText.TextStyle = fyne.TextStyle{Bold: true, Monospace: true}

	errStr := ""
	if p.errors > 0 {
		errStr = fmt.Sprintf(" · E:%d", p.errors)
	}
	uptimeStr := ""
	if !p.createdAt.IsZero() {
		uptimeStr = fmt.Sprintf(" · ⌁%s", fmtDur(time.Since(p.createdAt)))
	}
	caption := canvas.NewText(
		fmt.Sprintf("R%d/W%d · IN:%s OUT:%s%s%s",
			p.readN, p.writeN,
			fmtBytes(p.bytesIn), fmtBytes(p.bytesOut),
			errStr, uptimeStr),
		textGrey)
	caption.TextSize = 10

	return container.NewVBox(
		container.NewHBox(labelText, caption),
		bar,
	)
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

func (r *coloredBarRenderer) MinSize() fyne.Size { return fyne.NewSize(60, 10) }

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
