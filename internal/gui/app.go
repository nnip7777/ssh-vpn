package gui

import (
	"fmt"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/app"
	"fyne.io/fyne/v2/canvas"
	"github.com/nnip7777/ssh-vpn/internal/client"
	"github.com/nnip7777/ssh-vpn/internal/config"
	"github.com/nnip7777/ssh-vpn/internal/version"
	"go.uber.org/zap"
)

type App struct {
	fyneApp      fyne.App
	mainWin      fyne.Window
	tray         *Tray
	updater      *Updater
	client       *client.Client
	config       *config.Config
	logger       *zap.Logger
	statusCh     chan StatusUpdate
	configPath   string
	routingState *RoutingState
	monUI        *monitorUI
	logManager   *LogManager
	throttle     *ThrottleDetector
	contentTabs  *fyne.Container
	mainStatus   *canvas.Text
	errStatus    *canvas.Text
	monTotalIn   *canvas.Text
	monTotalOut  *canvas.Text
	monChannels  *canvas.Text
	monStopCh    chan struct{}
}

type StatusUpdate struct {
	Connected bool
	Running   bool
	Error     string
	// Notice is a non-fatal connection event (reconnect, TLS fallback) —
	// shown in the statusbar only, no popup.
	Notice string
}

func New(cfg *config.Config, logger *zap.Logger, configPath string) *App {
	fyneApp := app.NewWithID("com.sshvpn.client")
	fyneApp.Settings().SetTheme(&NeonTheme{})
	mainWin := fyneApp.NewWindow("SSH VPN Client")
	mainWin.Resize(fyne.NewSize(900, 600))

	a := &App{
		fyneApp:    fyneApp,
		mainWin:    mainWin,
		config:     cfg,
		logger:     logger,
		configPath: configPath,
		statusCh:   make(chan StatusUpdate, 10),
		routingState: &RoutingState{
			Mode:         RoutingModeFull,
			SelectedApps: make(map[string]bool),
		},
		throttle: NewThrottleDetector(),
	}

	a.tray = NewTray(a)
	a.updater = NewUpdater(version.Version, logger)

	return a
}

func (a *App) Run() {
	a.setupUI()
	a.mainWin.Show()
	go a.tray.Setup()
	a.fyneApp.Run()
}

func (a *App) GetVersion() string {
	return version.String()
}

func (a *App) GetStatus() StatusUpdate {
	select {
	case s := <-a.statusCh:
		return s
	default:
		return StatusUpdate{}
	}
}

func (a *App) StartClient() {
	// Guard by running state, not IsConnected: a wedged/stopped client can
	// report "not connected" while still holding the TUN and routes —
	// replacing it without Stop() leaked the old instance (two utuns,
	// "File exists" on route add → blackhole).
	if a.client != nil && a.client.IsRunning() {
		return
	}
	if a.client != nil {
		a.LogInfo("CONNECT", "Client", "Stopping previous client instance...")
		a.StopClient()
	}

	a.LogInfo("CONNECT", "Client", "Initializing client connection...")

	c, err := client.New(a.config, a.logger)
	if err != nil {
		a.logger.Error("failed to create client", zap.Error(err))
		a.LogError("CONNECT", "Client", fmt.Sprintf("Failed to create client: %v", err))
		a.statusCh <- StatusUpdate{Error: err.Error()}
		return
	}

	c.SetConfigPath(a.configPath)
	c.SetNoticeHook(func(msg string) {
		select {
		case a.statusCh <- StatusUpdate{Notice: msg}:
		default: // never block the connection goroutine on a full UI channel
		}
	})

	a.LogInfo("CONNECT", "Client", "Connecting to server...")
	if err := c.Connect(); err != nil {
		a.logger.Error("failed to connect", zap.Error(err))
		a.LogError("CONNECT", "Client", fmt.Sprintf("Connection failed: %v", err))
		a.statusCh <- StatusUpdate{Error: err.Error()}
		return
	}

	a.LogInfo("CONNECT", "Client", "Starting tunnel...")
	if err := c.Start(); err != nil {
		a.logger.Error("failed to start", zap.Error(err))
		a.LogError("CONNECT", "Client", fmt.Sprintf("Start failed: %v", err))
		a.statusCh <- StatusUpdate{Error: err.Error()}
		return
	}

	a.client = c
	a.monStopCh = make(chan struct{})
	a.statusCh <- StatusUpdate{Connected: true, Running: true}
	a.LogSuccess("CONNECT", "Client", "Client started successfully")
	a.logger.Info("client started")
}

func (a *App) StopClient() {
	if a.client == nil {
		return
	}

	a.LogInfo("DISCONNECT", "Client", "Stopping client...")

	if a.monStopCh != nil {
		close(a.monStopCh)
		a.monStopCh = nil
	}

	a.client.Stop()
	a.client = nil
	a.statusCh <- StatusUpdate{Connected: false, Running: false}
	a.LogSuccess("DISCONNECT", "Client", "Client stopped")
	a.logger.Info("client stopped")
}
