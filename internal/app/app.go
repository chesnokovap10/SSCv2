// Package app runs the SSCv2 tray and coordinates Windows playback.
package app

import (
	"os"
	"path/filepath"
	"sync"
	"time"

	"golang.org/x/sys/windows"

	"sscv2/internal/audio"
	"sscv2/internal/buds"
	"sscv2/internal/config"
	"sscv2/internal/driver"
	"sscv2/internal/i18n"
	"sscv2/internal/ipc"
	"sscv2/internal/logx"
	"sscv2/internal/profiles"
	"sscv2/internal/tray"
)

// T is the text in the chosen language.
var T = i18n.T

// App is the tray application state.
type App struct {
	t *tray.Tray

	queuedMode   config.Mode
	modeDispatch bool
	opMu         sync.Mutex // one mode switch / privileged op at a time

	mu            sync.Mutex
	s             *config.Settings
	mode          config.Mode // effective mode
	busy          string
	pendingUHQ    bool
	eng           *workerProcess
	volumeSave    *time.Timer
	native        *nativeProcess
	nativeWaiting *nativeProcess // last worker, while waiting for its headphones to return
	resumeEngine  *workerProcess // old process being replaced after system sleep
	resumeNative  *nativeProcess
	st            ipc.EngineStatus
	scan          []ipc.Found
	scanning      bool
	adapter       driver.Status
	crashes       []time.Time
	quitting      bool
	// restoreMode: how the headphones' level is restored after "Off"
	// (ctl "restore <mode>", for diagnostics; not persisted).
	restoreMode   string
	driverVariant string
	// volSettled: closed when the level carried to the headphones in
	// Windows was applied (exit waits for it)
	volSettled        chan struct{}
	stopVolumeRestore func() // guarded by opMu
	// carry: audio routing left by an engine stopped for a restart
	carry               *ipc.AudioCarry
	menuText            map[int]string
	menuEnvironment     *menuEnvironment
	windowsBuds         windowsBudsStatus
	budsIOMu            sync.Mutex
	pendingEqualizer    *budsSettingRequest
	failedEqualizer     *budsSettingRequest
	equalizerDevice     string
	lastEqualizer       *uint8
	noiseDevice         string
	lastNoiseControl    *buds.NoiseControl
	pendingNoiseControl *budsSettingRequest
	menuReading         bool
	menuDeviceIDs       map[menuDeviceKey]int
	menuDeviceTargets   []menuDevice
	deviceProfiles      *profiles.ProfileStore
}

func logf(f string, a ...any) { logx.Printf(f, a...) }

// Run starts the tray. Returns the process exit code.
func Run() int {
	logx.Open(config.LogDir(), "tray.log", "tray")
	s, loadErr := config.Load()
	if loadErr != nil {
		logf("settings: %v", loadErr)
	}
	i18n.Set(s.Lang)
	if installOrUpdate() {
		return 0 // the installed copy runs now
	}
	name, _ := windows.UTF16PtrFromString(`Local\SSCv2Tray`)
	h, err := windows.CreateMutex(nil, true, name)
	if err == windows.ERROR_ALREADY_EXISTS {
		tray.Info("SSCv2", T("SSCv2 уже запущена - значок в области уведомлений.", "SSCv2 is already running - see the icon in the notification area."))
		return 0
	}
	defer windows.CloseHandle(h)
	logf("tray start, version %s, %s", ipc.Version, selfPath())

	deviceProfiles, err := profiles.OpenProfiles(filepath.Join(config.UserDir(), profiles.ProfileFilename))
	if err != nil {
		logf("bitrate profiles: %v", err)
	}
	a := &App{mode: config.ModeOff, s: s, deviceProfiles: deviceProfiles}
	defer a.flushVolumeSave()
	if a.s.Debug {
		logx.SetDebug(true)
	}
	a.t = &tray.Tray{Menu: a.liveMenu, Command: a.command, Resume: a.onResume, DismissBefore: func(id int) bool {
		switch id {
		case idExit, idInfo, idRepository, idTestSigning:
			return true
		default:
			return false
		}
	}, VolumeKey: a.volumeKey, Volume: a.sliderVolume, SetVolume: a.setSliderVolume, ToggleMute: func() { a.adjustVolume(idVolMute) }}
	a.t.Ready = func() {
		if loadErr != nil {
			a.t.Balloon("SSCv2", T("Не удалось прочитать settings.json. Запись отключена до исправления файла и перезапуска.", "Cannot read settings.json. Saving disabled until the file is repaired and SSCv2 restarted."), 2)
		}
		go a.startup()
		go a.serveCtl()
	}
	if err := a.t.Run(tray.Gray, "SSCv2"); err != nil {
		logf("tray: %v", err)
		return 1
	}
	return 0
}

func selfPath() string {
	p, _ := os.Executable()
	return p
}

func (a *App) startup() {
	if err := audio.InitCOM(); err != nil {
		logf("COM: %v", err)
	}
	if logx.Debug() {
		a.startMonitor()
	}
	a.initializePlayback()
	a.refresh()

	go func() {
		var lastProfileError string
		for {
			profileError := ""
			if err := a.deviceProfiles.Refresh(); err != nil {
				profileError = err.Error()
				if profileError != lastProfileError {
					logf("device profiles: %v", err)
				}
			}
			lastProfileError = profileError
			a.pollWindowsBattery()
			a.t.RefreshMenu()
			time.Sleep(10 * time.Second)
		}
	}()
	for {
		time.Sleep(10 * time.Second)
		a.mu.Lock()
		idle := a.busy == ""
		a.mu.Unlock()
		if idle {
			a.refreshAdapter()
			a.refresh()
		}
	}
}
