package gui

import (
	"encoding/json"
	"fmt"
	"image/color"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/nnip7777/ssh-vpn/internal/config"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/canvas"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/dialog"
	"fyne.io/fyne/v2/layout"
	"fyne.io/fyne/v2/widget"
	"github.com/nnip7777/ssh-vpn/internal/singlerun"
)

func (a *App) setupUI() {
	header := a.createHeader()
	statusBar := a.createStatusBar()

	dashboardPages := []fyne.CanvasObject{
		a.createMainDashboard(),
		a.createLogDashboard(),
		a.createRoutingDashboard(),
		a.createSettingsDashboard(),
		a.createDebugDashboard(),
		a.createHelpDashboard(),
	}

	a.contentTabs = container.NewStack(dashboardPages...)

	sidebar := a.createSidebar(dashboardPages)

	sidebarBg := canvas.NewRectangle(color.NRGBA{R: 13, G: 17, B: 30, A: 255})
	sidebarArea := container.NewStack(sidebarBg, sidebar)

	contentBg := canvas.NewRectangle(darkBg)
	contentArea := container.NewStack(contentBg, a.contentTabs)

	mainArea := container.NewHSplit(sidebarArea, contentArea)
	mainArea.Offset = 140.0 / 900.0

	root := container.NewBorder(header, statusBar, nil, nil, mainArea)
	a.mainWin.SetContent(root)

	a.switchTab(0, dashboardPages)
	a.initLogging()
	go a.statusUpdater()

	a.mainWin.SetCloseIntercept(func() {
		dialog.ShowConfirm("Quit", "Stop VPN and quit?", func(ok bool) {
			if ok {
				a.StopClient()
				if a.logManager != nil {
					a.logManager.Close()
				}
				a.fyneApp.Quit()
			}
		}, a.mainWin)
	})
}

func (a *App) statusUpdater() {
	ticker := time.NewTicker(1 * time.Second)
	defer ticker.Stop()
	for range ticker.C {
		// Drain status updates: errors written to statusCh used to be never
		// read (GetStatus had no callers) — the client "said nothing" on a
		// wrong password etc. Surface them: statusbar line + popup.
	drain:
		for {
			select {
			case s := <-a.statusCh:
				switch {
				case s.Error != "":
					msg := s.Error
					if len(msg) > 90 {
						msg = msg[:90] + "…"
					}
					if a.errStatus != nil {
						a.errStatus.Text = "ERROR: " + msg
						a.errStatus.Color = dangerRed
						a.errStatus.Refresh()
					}
					showErrorCopyable(a.mainWin, "Ошибка", fmt.Errorf("%s", s.Error))
				case s.Notice != "":
					msg := s.Notice
					if len(msg) > 90 {
						msg = msg[:90] + "…"
					}
					if a.errStatus != nil {
						a.errStatus.Text = msg
						a.errStatus.Color = neonCyan
						a.errStatus.Refresh()
					}
				default:
					continue
				}
			default:
				break drain
			}
		}

		if a.mainStatus == nil {
			continue
		}
		if a.client != nil && a.client.IsConnected() {
			a.mainStatus.Text = "CONNECTED"
			a.mainStatus.Color = neonGreen
			if a.errStatus != nil && a.errStatus.Text != "" {
				a.errStatus.Text = ""
				a.errStatus.Refresh()
			}
		} else {
			a.mainStatus.Text = "DISCONNECTED"
			a.mainStatus.Color = dangerRed
		}
		a.mainStatus.Refresh()
	}
}

func (a *App) createHeader() fyne.CanvasObject {
	logo := canvas.NewText("SSH VPN", neonCyan)
	logo.TextSize = 20
	logo.TextStyle = fyne.TextStyle{Bold: true}

	versionText := canvas.NewText("v0.3.1", textGrey)
	versionText.TextSize = 12

	left := container.NewHBox(logo, versionText, layout.NewSpacer())

	statusText := canvas.NewText("SYSTEM_STATUS: OPERATIONAL", neonGreen)
	statusText.TextSize = 11
	right := container.NewHBox(statusText)

	return container.NewStack(
		canvas.NewRectangle(color.NRGBA{R: 13, G: 17, B: 30, A: 255}),
		container.NewBorder(nil, nil, left, right, nil),
	)
}

func (a *App) createSidebar(pages []fyne.CanvasObject) fyne.CanvasObject {
	labels := []string{"Main", "Log", "Routing", "Settings", "Debug", "Help"}
	var buttons []*widget.Button

	for i, label := range labels {
		idx := i
		btn := widget.NewButton(label, nil)
		btn.Importance = widget.LowImportance
		if idx == 0 {
			btn.Importance = widget.HighImportance
		}
		btn.OnTapped = func() {
			for j, b := range buttons {
				if j == idx {
					b.Importance = widget.HighImportance
				} else {
					b.Importance = widget.LowImportance
				}
				b.Refresh()
			}
			a.switchTab(idx, pages)
		}
		buttons = append(buttons, btn)
	}

	quitBtn := widget.NewButton("Quit", func() {
		dialog.ShowConfirm("Quit", "Stop VPN and quit?", func(ok bool) {
			if ok {
				a.StopClient()
				a.fyneApp.Quit()
			}
		}, a.mainWin)
	})
	quitBtn.Importance = widget.DangerImportance

	sidebarContent := container.NewVBox(layout.NewSpacer())
	for _, b := range buttons {
		sidebarContent.Objects = append(sidebarContent.Objects, b)
	}
	sidebarContent.Objects = append(sidebarContent.Objects,
		layout.NewSpacer(),
		quitBtn,
	)

	return container.NewPadded(sidebarContent)
}

func (a *App) switchTab(index int, pages []fyne.CanvasObject) {
	for i, p := range pages {
		if i == index {
			p.Show()
		} else {
			p.Hide()
		}
	}
}

func (a *App) createStatusBar() fyne.CanvasObject {
	timeText := canvas.NewText(fmt.Sprintf("UPTIME: %s", time.Now().Format("15:04:05")), textGrey)
	timeText.TextSize = 11

	statusText := canvas.NewText("SECURE_CONNECTION", neonGreen)
	statusText.TextSize = 11

	// Last connection error (password etc.) — filled by statusUpdater.
	a.errStatus = canvas.NewText("", dangerRed)
	a.errStatus.TextSize = 11

	latencyText := canvas.NewText("LATENCY: --ms", textGrey)
	latencyText.TextSize = 11

	go func() {
		ticker := time.NewTicker(1 * time.Second)
		defer ticker.Stop()
		for range ticker.C {
			timeText.Text = fmt.Sprintf("UPTIME: %s", time.Now().Format("15:04:05"))
			timeText.Refresh()
		}
	}()

	left := container.NewHBox(statusText, layout.NewSpacer(), a.errStatus, latencyText)
	right := container.NewHBox(timeText)

	return container.NewStack(
		canvas.NewRectangle(color.NRGBA{R: 13, G: 17, B: 30, A: 255}),
		container.NewBorder(nil, nil, left, right, nil),
	)
}

func (a *App) createMainDashboard() fyne.CanvasObject {
	a.mainStatus = canvas.NewText("DISCONNECTED", dangerRed)
	a.mainStatus.TextSize = 20
	a.mainStatus.TextStyle = fyne.TextStyle{Bold: true}

	statusTitle := canvas.NewText("CONNECTION STATUS", textGrey)
	statusTitle.TextSize = 10

	statusBox := container.NewVBox(statusTitle, a.mainStatus)
	statusBg := canvas.NewRectangle(darkPanel)
	statusCard := container.NewStack(statusBg, container.NewPadded(statusBox))

	serverTitle := canvas.NewText("SERVER", textGrey)
	serverTitle.TextSize = 10
	serverVal := canvas.NewText(fmt.Sprintf("%s:%d", a.config.Client.ServerAddr, a.config.Client.ServerPort), neonCyan)
	serverVal.TextSize = 16
	serverVal.TextStyle = fyne.TextStyle{Bold: true}
	serverCard := container.NewStack(canvas.NewRectangle(darkPanel), container.NewPadded(container.NewVBox(serverTitle, serverVal)))

	tunTitle := canvas.NewText("TUN INTERFACE", textGrey)
	tunTitle.TextSize = 10
	tunVal := canvas.NewText(fmt.Sprintf("%s (%s)", a.config.Client.TUNName, a.config.Client.TUNAddr), neonMagenta)
	tunVal.TextSize = 16
	tunVal.TextStyle = fyne.TextStyle{Bold: true}
	tunCard := container.NewStack(canvas.NewRectangle(darkPanel), container.NewPadded(container.NewVBox(tunTitle, tunVal)))

	topRow := container.NewGridWithColumns(3, statusCard, serverCard, tunCard)

	connectBtn := widget.NewButton("CONNECT", func() {
		go a.StartClient()
	})
	connectBtn.Importance = widget.HighImportance

	disconnectBtn := widget.NewButton("DISCONNECT", func() {
		go a.StopClient()
	})
	disconnectBtn.Importance = widget.DangerImportance

	buttons := container.NewGridWithColumns(2, connectBtn, disconnectBtn)

	a.monTotalIn = canvas.NewText("0 B", neonCyan)
	a.monTotalIn.TextSize = 13
	a.monTotalIn.TextStyle = fyne.TextStyle{Bold: true}

	a.monTotalOut = canvas.NewText("0 B", neonMagenta)
	a.monTotalOut.TextSize = 13
	a.monTotalOut.TextStyle = fyne.TextStyle{Bold: true}

	a.monChannels = canvas.NewText("R0 / W0", neonGreen)
	a.monChannels.TextSize = 13
	a.monChannels.TextStyle = fyne.TextStyle{Bold: true}

	trafficBar := container.NewHBox(
		canvas.NewText("IN:", textGrey), a.monTotalIn,
		canvas.NewText("  ", nil),
		canvas.NewText("OUT:", textGrey), a.monTotalOut,
		canvas.NewText("  ", nil),
		canvas.NewText("CH:", textGrey), a.monChannels,
	)

	channelPanel := NewNeonPanel("CHANNEL STATUS", a.createMonitorTab())

	return container.NewBorder(
		container.NewVBox(topRow, buttons, widget.NewSeparator(), trafficBar),
		nil, nil, nil,
		channelPanel,
	)
}

func (a *App) createRoutingDashboard() fyne.CanvasObject {
	title := canvas.NewText("ROUTING CONFIGURATION", neonCyan)
	title.TextSize = 16
	title.TextStyle = fyne.TextStyle{Bold: true}

	return container.NewBorder(
		container.NewVBox(title, widget.NewSeparator()),
		nil, nil, nil,
		a.createRoutingTab(),
	)
}

func (a *App) createSettingsDashboard() fyne.CanvasObject {
	title := canvas.NewText("SYSTEM SETTINGS", neonCyan)
	title.TextSize = 16
	title.TextStyle = fyne.TextStyle{Bold: true}

	return container.NewBorder(
		container.NewVBox(title, widget.NewSeparator()),
		nil, nil, nil,
		a.createSettingsTab(),
	)
}

func (a *App) createDebugDashboard() fyne.CanvasObject {
	title := canvas.NewText("DIAGNOSTIC TOOLS", neonCyan)
	title.TextSize = 16
	title.TextStyle = fyne.TextStyle{Bold: true}

	return container.NewBorder(
		container.NewVBox(title, widget.NewSeparator()),
		nil, nil, nil,
		a.createDebugTab(),
	)
}

func (a *App) createHelpDashboard() fyne.CanvasObject {
	title := canvas.NewText("ABOUT", neonCyan)
	title.TextSize = 16
	title.TextStyle = fyne.TextStyle{Bold: true}

	return container.NewBorder(
		container.NewVBox(title, widget.NewSeparator()),
		nil, nil, nil,
		a.createHelpTab(),
	)
}

// showErrorCopyable shows err in a dialog whose message is a selectable
// Entry (fyne's ShowError text cannot be selected/copied).
func showErrorCopyable(parent fyne.Window, title string, err error) {
	msg := err.Error()
	e := widget.NewEntry()
	e.SetText(msg)
	e.MultiLine = true
	e.Wrapping = fyne.TextWrapBreak
	e.SetMinRowsVisible(4)
	e.Disabled() // selectable but not editable
	// ShowCustom sizes the window to content MinSize — a long single-line
	// error produced a tiny unusable dialog. GridWrap forces min width560.
	dialog.ShowCustom(title, "Close",
		container.NewGridWrap(fyne.NewSize(560, 0), e), parent)
}

func joinInts(v []int) string {
	parts := make([]string, 0, len(v))
	for _, x := range v {
		parts = append(parts, fmt.Sprintf("%d", x))
	}
	return strings.Join(parts, ",")
}

func (a *App) createSettingsTab() fyne.CanvasObject {
	cli := a.config.Client

	serverEntry := widget.NewEntry()
	serverEntry.SetText(cli.ServerAddr)

	portEntry := widget.NewEntry()
	portEntry.SetText(fmt.Sprintf("%d", cli.ServerPort))

	usernameEntry := widget.NewEntry()
	usernameEntry.SetText(cli.Username)

	passwordEntry := widget.NewPasswordEntry()
	passwordEntry.SetText(cli.Password)

	encSelect := widget.NewSelect([]string{"aes256-gcm", "chacha20-poly1305", "none"}, nil)
	if a.config.Security.Encryption != "" {
		encSelect.SetSelected(a.config.Security.Encryption)
	}

	tunNameEntry := widget.NewEntry()
	tunNameEntry.SetText(cli.TUNName)

	tunAddrEntry := widget.NewEntry()
	tunAddrEntry.SetText(cli.TUNAddr)

	extraPortsEntry := widget.NewEntry()
	{
		parts := []string{}
		for _, p := range cli.ExtraPorts {
			parts = append(parts, fmt.Sprintf("%d", p))
		}
		extraPortsEntry.SetText(strings.Join(parts, ","))
	}
	extraPortsEntry.PlaceHolder = "2223,2224,2225"

	autoConnectCheck := widget.NewCheck("Auto-connect on startup", nil)
	autoConnectCheck.SetChecked(cli.AutoConnect)

	// --- client.yaml settings (all editable here; file = fallback) ---
	lockEntry := widget.NewEntry()
	// Show the EFFECTIVE path (resolved default when not set in client.yaml)
	// so it's obvious what will be used and can be pinned explicitly.
	lockEntry.SetText(singlerun.Resolve(cli.LockPath))

	rotMinEntry := widget.NewEntry()
	rotMinEntry.SetText(fmt.Sprintf("%d", cli.RotateMinutes))

	rotJitterEntry := widget.NewEntry()
	rotJitterEntry.SetText(fmt.Sprintf("%.2f", cli.RotateJitter))

	rotRandCheck := widget.NewCheck("Random port on rotation", nil)
	rotRandCheck.SetChecked(cli.RotateRandomPort)

	kaJitterEntry := widget.NewEntry()
	kaJitterEntry.SetText(fmt.Sprintf("%.2f", cli.KeepaliveJitter))

	refreshJitterEntry := widget.NewEntry()
	refreshJitterEntry.SetText(fmt.Sprintf("%.2f", cli.RefreshJitter))

	tlsPortsEntry := widget.NewEntry()
	{
		ports := []int{}
		if cli.TLSPort > 0 {
			ports = append(ports, cli.TLSPort)
		}
		ports = append(ports, cli.TLSPorts...)
		parts := []string{}
		for _, p := range ports {
			parts = append(parts, fmt.Sprintf("%d", p))
		}
		tlsPortsEntry.SetText(strings.Join(parts, ","))
	}
	tlsPortsEntry.PlaceHolder = "8443,9443,10443 (0/пусто = off)"

	tlsEnabledCheck := widget.NewCheck("SSH-over-TLS (выкл = только обычный SSH)", nil)
	tlsEnabledCheck.SetChecked(cli.TLSEnabled)

	tlsFPEmtry := widget.NewEntry()
	tlsFPEmtry.SetText(cli.TLSFingerprint)
	tlsFPEmtry.PlaceHolder = "sha256 (auto-pinned on first connect)"

	tlsMimicryCheck := widget.NewCheck("TLS mimicry (Chrome hello)", nil)
	tlsMimicryCheck.SetChecked(cli.TLSMimicry)

	tlsSNIEntry := widget.NewEntry()
	tlsSNIEntry.SetText(cli.TLSSNI)
	tlsSNIEntry.PlaceHolder = "whitelisted domain, e.g. www.yandex.ru"

	fontEntry := widget.NewEntry()
	{
		fs := cli.MonitorFontSize
		if fs == 0 {
			fs = 11
		}
		fontEntry.SetText(fmt.Sprintf("%d", fs))
	}
	fontEntry.PlaceHolder = "9..24 (default 11)"

	// --- Tuning (buffers/windows) — see config.TuningConfig ---
	tun := a.config.TuningOr()
	tunWindowEntry := widget.NewEntry()
	tunWindowEntry.SetText(fmt.Sprintf("%d", tun.SSHWindowKB))
	tunWindowEntry.PlaceHolder = "SSH window KB (default 128)"
	tunDLQEntry := widget.NewEntry()
	tunDLQEntry.SetText(fmt.Sprintf("%d", tun.DownloadQueue))
	tunDLQEntry.PlaceHolder = "download queue (default 32)"
	tunULQEntry := widget.NewEntry()
	tunULQEntry.SetText(fmt.Sprintf("%d", tun.UploadQueue))
	tunULQEntry.PlaceHolder = "upload queue (default 512)"
	tunTCPEntry := widget.NewEntry()
	tunTCPEntry.SetText(fmt.Sprintf("%d", tun.TCPReadBuf))
	tunTCPEntry.PlaceHolder = "TCP buf bytes (default 262144)"
	tunTxQEntry := widget.NewEntry()
	tunTxQEntry.SetText(fmt.Sprintf("%d", tun.TxQLen))
	tunTxQEntry.PlaceHolder = "txqueuelen (default 100)"

	// refreshForm re-reads a.config into all visible entries (after fetch).
	refreshForm := func() {
		c := a.config.Client
		serverEntry.SetText(c.ServerAddr)
		portEntry.SetText(fmt.Sprintf("%d", c.ServerPort))
		extraPortsEntry.SetText(joinInts(c.ExtraPorts))
		tlsPortsEntry.SetText(joinInts(c.TLSPorts))
		tunNameEntry.SetText(c.TUNName)
		tunAddrEntry.SetText(c.TUNAddr)
		if a.config.Security.Encryption != "" {
			encSelect.SetSelected(a.config.Security.Encryption)
		}
		t := a.config.TuningOr()
		tunWindowEntry.SetText(fmt.Sprintf("%d", t.SSHWindowKB))
		tunDLQEntry.SetText(fmt.Sprintf("%d", t.DownloadQueue))
		tunULQEntry.SetText(fmt.Sprintf("%d", t.UploadQueue))
		tunTCPEntry.SetText(fmt.Sprintf("%d", t.TCPReadBuf))
		tunTxQEntry.SetText(fmt.Sprintf("%d", t.TxQLen))
	}

	var fetchBtn *widget.Button
	fetchBtn = widget.NewButton("Конфиг с сервера", func() {
		if a.client == nil || !a.client.IsRunning() {
			showErrorCopyable(a.mainWin, "Ошибка", fmt.Errorf("not connected — connect first"))
			return
		}
		fetchBtn.Disable()
		go func() {
			data, err := a.client.FetchServerConfig()
			{
				fetchBtn.Enable()
				if err != nil {
					showErrorCopyable(a.mainWin, "Конфиг с сервера", fmt.Errorf("fetch config: %w", err))
					return
				}
				// Merge remote config into local: tuning + channels + security + ports.
				var remote struct {
					ExtraPorts []int                  `json:"extra_ports"`
					TLSPorts   []int                  `json:"tls_ports"`
					MTU        int                    `json:"mtu"`
					Channels   *config.ChannelsConfig `json:"channels"`
					Security   *config.SecurityConfig `json:"security"`
					Tuning     *config.TuningConfig   `json:"tuning"`
				}
				if err := json.Unmarshal(data, &remote); err != nil {
					showErrorCopyable(a.mainWin, "Конфиг с сервера", fmt.Errorf("parse remote config: %w", err))
					return
				}
				if len(remote.ExtraPorts) > 0 {
					a.config.Client.ExtraPorts = remote.ExtraPorts
				}
				if len(remote.TLSPorts) > 0 {
					a.config.Client.TLSPorts = remote.TLSPorts
				}
				if remote.MTU > 0 {
					a.config.Client.MTU = remote.MTU
				}
				if remote.Channels != nil {
					a.config.Channels.MinRead = remote.Channels.MinRead
					a.config.Channels.MaxRead = remote.Channels.MaxRead
					a.config.Channels.MinWrite = remote.Channels.MinWrite
					a.config.Channels.MaxWrite = remote.Channels.MaxWrite
					a.config.Channels.ReadRatio = remote.Channels.ReadRatio
					a.config.Channels.WriteRatio = remote.Channels.WriteRatio
				}
				if remote.Security != nil {
					a.config.Security = *remote.Security
				}
				if remote.Tuning != nil {
					a.config.Tuning = *remote.Tuning
				}
				if a.configPath != "" {
					if err := config.Save(a.configPath, a.config); err != nil {
						showErrorCopyable(a.mainWin, "Сохранение", fmt.Errorf("save client.yaml: %w", err))
						return
					}
				}
				refreshForm()
				dialog.ShowInformation("Конфиг с сервера",
					"Принято и сохранено в client.yaml.\nDisconnect → Connect чтобы применить буферы/окна.", a.mainWin)
			}
		}()
	})
	fetchBtn.Importance = widget.MediumImportance

	saveBtn := widget.NewButton("Save", func() {
		port, err := strconv.Atoi(portEntry.Text)
		if err != nil || port <= 0 || port > 65535 {
			dialog.ShowError(fmt.Errorf("invalid port: %q", portEntry.Text), a.mainWin)
			return
		}
		rotMin, err := strconv.Atoi(rotMinEntry.Text)
		if err != nil || rotMin < 0 {
			dialog.ShowError(fmt.Errorf("invalid rotate_minutes: %q", rotMinEntry.Text), a.mainWin)
			return
		}
		rotJit, err := strconv.ParseFloat(rotJitterEntry.Text, 64)
		if err != nil || rotJit < 0 || rotJit >= 1 {
			dialog.ShowError(fmt.Errorf("invalid rotate_jitter (0..0.9): %q", rotJitterEntry.Text), a.mainWin)
			return
		}
		kaJit, err := strconv.ParseFloat(kaJitterEntry.Text, 64)
		if err != nil || kaJit < 0 || kaJit >= 1 {
			dialog.ShowError(fmt.Errorf("invalid keepalive_jitter (0..0.9): %q", kaJitterEntry.Text), a.mainWin)
			return
		}
		refJit, err := strconv.ParseFloat(refreshJitterEntry.Text, 64)
		if err != nil || refJit < 0 || refJit >= 1 {
			dialog.ShowError(fmt.Errorf("invalid refresh_jitter (0..0.9): %q", refreshJitterEntry.Text), a.mainWin)
			return
		}
		var extraPorts []int
		for _, part := range strings.Split(extraPortsEntry.Text, ",") {
			part = strings.TrimSpace(part)
			if part == "" {
				continue
			}
			ep, err := strconv.Atoi(part)
			if err != nil || ep <= 0 || ep > 65535 || ep == port {
				dialog.ShowError(fmt.Errorf("invalid extra_ports entry: %q", part), a.mainWin)
				return
			}
			extraPorts = append(extraPorts, ep)
		}
		var tlsPorts []int
		for _, part := range strings.Split(tlsPortsEntry.Text, ",") {
			part = strings.TrimSpace(part)
			if part == "" {
				continue
			}
			tp, err := strconv.Atoi(part)
			if err != nil || tp <= 0 || tp > 65535 {
				dialog.ShowError(fmt.Errorf("invalid tls_ports entry: %q", part), a.mainWin)
				return
			}
			tlsPorts = append(tlsPorts, tp)
		}

		monFont, err := strconv.Atoi(fontEntry.Text)
		if err != nil || monFont < 9 || monFont > 24 {
			dialog.ShowError(fmt.Errorf("invalid monitor font size (9..24): %q", fontEntry.Text), a.mainWin)
			return
		}

		old := a.config.Client
		oldTLSPorts := fmt.Sprint(old.TLSPorts)
		if old.TLSPort > 0 {
			oldTLSPorts = fmt.Sprintf("%d,%s", old.TLSPort, oldTLSPorts)
		}
		oldExtraPorts := fmt.Sprint(old.ExtraPorts)
		a.config.Client.ServerAddr = serverEntry.Text
		a.config.Client.ServerPort = port
		a.config.Client.Username = usernameEntry.Text
		a.config.Client.Password = passwordEntry.Text
		a.config.Client.TUNName = tunNameEntry.Text
		a.config.Client.TUNAddr = tunAddrEntry.Text
		a.config.Client.AutoConnect = autoConnectCheck.Checked
		a.config.Client.ExtraPorts = extraPorts
		a.config.Client.LockPath = lockEntry.Text
		a.config.Client.RotateMinutes = rotMin
		a.config.Client.RotateJitter = rotJit
		a.config.Client.RotateRandomPort = rotRandCheck.Checked
		a.config.Client.KeepaliveJitter = kaJit
		a.config.Client.RefreshJitter = refJit
		a.config.Client.TLSEnabled = tlsEnabledCheck.Checked
		a.config.Client.TLSPort = 0 // normalized into tls_ports
		a.config.Client.TLSPorts = tlsPorts
		a.config.Client.TLSFingerprint = tlsFPEmtry.Text
		a.config.Client.TLSMimicry = tlsMimicryCheck.Checked
		a.config.Client.TLSSNI = tlsSNIEntry.Text
		a.config.Client.MonitorFontSize = monFont
		if encSelect.Selected != "" {
			a.config.Security.Encryption = encSelect.Selected
		}

		// Tuning fields (invalid → keep current).
		if v, err := strconv.Atoi(tunWindowEntry.Text); err == nil && v > 0 {
			a.config.Tuning.SSHWindowKB = v
		}
		if v, err := strconv.Atoi(tunDLQEntry.Text); err == nil && v > 0 {
			a.config.Tuning.DownloadQueue = v
		}
		if v, err := strconv.Atoi(tunULQEntry.Text); err == nil && v > 0 {
			a.config.Tuning.UploadQueue = v
		}
		if v, err := strconv.Atoi(tunTCPEntry.Text); err == nil && v > 0 {
			a.config.Tuning.TCPReadBuf = v
			a.config.Tuning.TCPWriteBuf = v
		}
		if v, err := strconv.Atoi(tunTxQEntry.Text); err == nil && v > 0 {
			a.config.Tuning.TxQLen = v
		}

		if a.configPath != "" {
			if err := config.Save(a.configPath, a.config); err != nil {
				showErrorCopyable(a.mainWin, "Сохранение", fmt.Errorf("save client.yaml: %w", err))
				return
			}
		}

		// Apply connection-affecting changes without restarting the app:
		// rebuild transports with the new settings.
		newTLSPorts := fmt.Sprint(a.config.Client.TLSPorts)
		connChanged := old.ServerAddr != a.config.Client.ServerAddr ||
			old.ServerPort != a.config.Client.ServerPort ||
			old.Username != a.config.Client.Username ||
			old.Password != a.config.Client.Password ||
			old.PrivateKeyPath != a.config.Client.PrivateKeyPath ||
			oldTLSPorts != newTLSPorts ||
			old.TLSEnabled != a.config.Client.TLSEnabled ||
			oldExtraPorts != fmt.Sprint(a.config.Client.ExtraPorts) ||
			old.TLSFingerprint != a.config.Client.TLSFingerprint ||
			old.TLSMimicry != a.config.Client.TLSMimicry ||
			old.TLSSNI != a.config.Client.TLSSNI
		if connChanged && a.client != nil && a.client.IsRunning() {
			go a.client.ReconnectNow()
			dialog.ShowInformation("Settings",
				"Saved to client.yaml — reconnecting with new settings…", a.mainWin)
			return
		}
		dialog.ShowInformation("Settings",
			"Saved to client.yaml — applies on next connect / restart (lock_path and TUN need a restart)", a.mainWin)
	})
	saveBtn.Importance = widget.HighImportance

	// Three sections in a scroll — the old single form was clipped by the
	// window edge (everything below TUN Address was invisible).
	sshForm := widget.NewForm(
		widget.NewFormItem("Server", serverEntry),
		widget.NewFormItem("SSH port", portEntry),
		widget.NewFormItem("Extra SSH ports", extraPortsEntry),
		widget.NewFormItem("Username", usernameEntry),
		widget.NewFormItem("Password", passwordEntry),
		widget.NewFormItem("Encryption", encSelect),
		widget.NewFormItem("TUN Name", tunNameEntry),
		widget.NewFormItem("TUN Address", tunAddrEntry),
		widget.NewFormItem("Lock path", lockEntry),
		widget.NewFormItem("Auto-connect", autoConnectCheck),
	)
	optForm := widget.NewForm(
		widget.NewFormItem("Rotate min", rotMinEntry),
		widget.NewFormItem("Rotate jitter", rotJitterEntry),
		widget.NewFormItem("Rand port", rotRandCheck),
		widget.NewFormItem("KA jitter", kaJitterEntry),
		widget.NewFormItem("Refresh jitter", refreshJitterEntry),
	)
	tlsForm := widget.NewForm(
		widget.NewFormItem("TLS enabled", tlsEnabledCheck),
		widget.NewFormItem("TLS ports", tlsPortsEntry),
		widget.NewFormItem("TLS fingerprint", tlsFPEmtry),
		widget.NewFormItem("TLS mimicry", tlsMimicryCheck),
		widget.NewFormItem("TLS SNI", tlsSNIEntry),
	)

	body := container.NewVBox(
		helpHeading("SSH / ПОДКЛЮЧЕНИЕ"),
		sshForm,
		widget.NewSeparator(),
		helpHeading("РОТАЦИЯ И ОБФУСКАЦИЯ"),
		optForm,
		widget.NewSeparator(),
		helpHeading("TLS (SSH-over-TLS)"),
		tlsForm,
		widget.NewSeparator(),
		helpHeading("МОНИТОР"),
		widget.NewForm(
			widget.NewFormItem("Font size", fontEntry),
		),
		widget.NewSeparator(),
		helpHeading("БУФЕРЫ / ОКНА (tuning)"),
		widget.NewForm(
			widget.NewFormItem("SSH window KB", tunWindowEntry),
			widget.NewFormItem("Download queue", tunDLQEntry),
			widget.NewFormItem("Upload queue", tunULQEntry),
			widget.NewFormItem("TCP buf (bytes)", tunTCPEntry),
			widget.NewFormItem("txqueuelen", tunTxQEntry),
		),
		widget.NewSeparator(),
	)
	scroll := container.NewVScroll(body)
	scroll.SetMinSize(fyne.NewSize(560, 380))

	buttons := container.NewHBox(fetchBtn, saveBtn)
	return container.NewBorder(nil, nil, nil, buttons, scroll)
}

func (a *App) createHelpTab() fyne.CanvasObject {
	versionLabel := widget.NewLabel(a.GetVersion())
	updateBtn := widget.NewButton("Check for Updates", func() {
		a.updater.CheckForUpdates(a.mainWin)
	})
	docURL, _ := url.Parse("https://github.com/nnip7777/ssh-vpn")

	header := container.NewVBox(
		widget.NewLabel("SSH VPN Client"),
		widget.NewSeparator(),
		widget.NewLabel("Version:"),
		versionLabel,
		updateBtn,
		widget.NewHyperlink("Documentation", docURL),
		widget.NewSeparator(),
	)

	body := container.NewVBox(
		helpHeading("ДИАГНОСТИКА · КОРОТКИЙ ТУТОРИАЛ"),
		helpPara("Связь пропала, «перезапуск не помогает» — действуйте по шагам:"),
		helpPara("1. Вкладка Log: если 5 попыток reconnect неудачны, клиент сам останавливается — это норма, а не зависание."),
		helpPara("2. Выполните команды раздела вашего ОС сверху вниз: каждая отвечает на один вопрос («что смотрит»), при проблеме — команда «что чинит»."),
		helpPara("3. Найден живой чужой процесс или протухшие маршруты → уберите их, затем Connect в трее."),
		helpPara("4. Всё чисто, а связности нет — смотрите лог клиента, затем сеть/провайдер."),
		helpPara("Клиент сам: чистит протухшие VPN-маршруты при старте, не запускается второй копией, переподключается сам и после сна машины обновляет маршрут до сервера."),
		widget.NewSeparator(),

		helpHeading("КОМАНДЫ · КЛИЕНТ macOS"),
		a.helpCmd("pgrep -fl ssh-vpn",
			"жив ли процесс клиента; зомби после зависшего Quit держит utun и маршруты — поэтому «перезапуск» не помогал",
			"kill -9 $(pgrep ssh-vpn)  # затем снова Connect"),
		a.helpCmd("netstat -nr | grep -E '^0/1|^128.0.0.0/1|utun'",
			"висят ли VPN-маршруты (0/1 + 128.0.0.0/1 = весь трафик в туннель); пусто = чисто",
			"перезапуск клиента — он сам зачищает такие маршруты при старте"),
		a.helpCmd("route -n get <IP-СЕРВЕРА>",
			"куда уходит трафик к серверу: gateway не из текущей сети (после сна/DHCP) = чёрная дыра, из-за неё «ребут единственный выход»",
			"sudo route -n delete -host <IP-СЕРВЕРА>  # клиент добавит заново сам"),
		a.helpCmd("ifconfig | grep utun",
			"живы ли utun-интерфейсы (мусор от старых запусков)",
			"kill -9 старого процесса — интерфейс исчезнет сам"),
		a.helpCmd("ping -c 3 1.1.1.1",
			"базальная связность: идёт ли вообще трафик через туннель",
			"—"),
		a.helpCmd("tail -f log/ssh-vpn-gui_*.log",
			"журнал: реконнекты, чистка маршрутов («stale VPN route»), причины остановок",
			"—"),
		widget.NewSeparator(),

		helpHeading("КОМАНДЫ · КЛИЕНТ Linux"),
		a.helpCmd("pgrep -fl ssh-vpn",
			"жив ли процесс клиента",
			"kill -9 $(pgrep ssh-vpn)"),
		a.helpCmd("ip route | grep -E '0.0.0.0/1|128.0.0.0/1|tun'",
			"висят ли VPN-маршруты / TUN-интерфейсы",
			"sudo ip route del 0.0.0.0/1; sudo ip route del 128.0.0.0/1"),
		a.helpCmd("ip route get <IP-СЕРВЕРА>",
			"куда уходит трафик к серверу (не ушёл ли в мёртвый туннель)",
			"убрать протухший маршрут командой ip route del …"),
		a.helpCmd("ip -br addr | grep tun",
			"жив ли TUN-интерфейс клиента (tun0/tun1)",
			"—"),
		a.helpCmd("ping -c 3 1.1.1.1",
			"базальная связность через туннель",
			"—"),
		a.helpCmd("tail -f log/ssh-vpn-gui_*.log",
			"журнал клиента",
			"—"),
		widget.NewSeparator(),

		helpHeading("КОМАНДЫ · СЕРВЕР (Linux VPS)"),
		a.helpCmd("systemctl status ssh-vpn-server",
			"жив ли сервис сервера",
			"sudo systemctl restart ssh-vpn-server"),
		a.helpCmd("tail -f /root/ssh-vpn/log/ssh-vpn-server_*.log",
			"логи сервера: event stats раз в 5 мин (ch_opened/ch_errors/tun_errors/sshd_conns) — агрегаты вместо миллиона строк",
			"—"),
		a.helpCmd("ip link show ssh-vpn0",
			"TUN-интерфейс сервера; после kill -9 бывает «file descriptor in bad state»",
			"sudo ip link delete ssh-vpn0 && sudo systemctl restart ssh-vpn-server"),
		a.helpCmd("sudo iptables -t nat -L POSTROUTING -n | grep MASQUERADE",
			"правило NAT для 10.8.0.0/24 — без него клиенты подключены, но не выходят в интернет",
			"sudo iptables -t nat -A POSTROUTING -s 10.8.0.0/24 -o eth0 -j MASQUERADE"),
		a.helpCmd("ss -tlnp | grep 2222",
			"слушает ли сервер порты (основной 2222 + extra-порты redundancy)",
			"sudo systemctl restart ssh-vpn-server"),
		a.helpCmd("sudo journalctl -u ssh-vpn-server -n 50 --no-pager",
			"старт/остановки сервиса и падения (сам лог пишется в файл выше)",
			"—"),
	)

	scroll := container.NewVScroll(body)
	scroll.SetMinSize(fyne.NewSize(0, 420))
	return container.NewBorder(header, nil, nil, nil, scroll)
}

func helpHeading(text string) fyne.CanvasObject {
	t := canvas.NewText(text, neonCyan)
	t.TextSize = 14
	t.TextStyle = fyne.TextStyle{Bold: true}
	return t
}

func helpPara(text string) fyne.CanvasObject {
	l := widget.NewLabel(text)
	l.Wrapping = fyne.TextWrapBreak
	return l
}

// helpCmd renders one diagnostic command: the command itself (monospace),
// what it checks, and the fix command (when there is one).
// Fyne labels are not selectable, so each command gets a Copy button —
// this tab is useless if you have to retype commands by hand.
func (a *App) helpCmd(cmd, checks, fix string) fyne.CanvasObject {
	cmdLabel := widget.NewLabel(cmd)
	cmdLabel.TextStyle = fyne.TextStyle{Monospace: true}
	cmdLabel.Wrapping = fyne.TextWrapBreak

	checksLabel := widget.NewLabel("смотрит: " + checks)
	checksLabel.Wrapping = fyne.TextWrapBreak

	objects := []fyne.CanvasObject{a.copyRow(cmd, cmdLabel), checksLabel}
	if fix != "" && fix != "—" {
		fixLabel := widget.NewLabel("чинит:   " + fix)
		fixLabel.TextStyle = fyne.TextStyle{Monospace: true}
		fixLabel.Wrapping = fyne.TextWrapBreak
		objects = append(objects, a.copyRow(fix, fixLabel))
	}
	objects = append(objects, widget.NewSeparator())
	return container.NewVBox(objects...)
}

// copyRow places a Copy button to the right of a command label:
// one click puts the raw command into the system clipboard.
func (a *App) copyRow(cmd string, label fyne.CanvasObject) fyne.CanvasObject {
	var btn *widget.Button
	btn = widget.NewButton("Copy", func() {
		if a.mainWin == nil {
			return
		}
		a.mainWin.Clipboard().SetContent(cmd)
		go func() {
			btn.SetText("✓")
			time.Sleep(1200 * time.Millisecond)
			btn.SetText("Copy")
		}()
	})
	return container.NewBorder(nil, nil, nil, btn, label)
}

func parsePort(s string) int {
	var port int
	fmt.Sscanf(s, "%d", &port)
	if port == 0 {
		port = 2222
	}
	return port
}
