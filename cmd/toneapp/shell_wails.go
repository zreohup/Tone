//go:build wails

package main

import (
	"context"
	"embed"
	"io/fs"
	"sync"

	"github.com/wailsapp/wails/v2"
	"github.com/wailsapp/wails/v2/pkg/logger"
	"github.com/wailsapp/wails/v2/pkg/menu"
	"github.com/wailsapp/wails/v2/pkg/menu/keys"
	"github.com/wailsapp/wails/v2/pkg/options"
	"github.com/wailsapp/wails/v2/pkg/options/assetserver"
	"github.com/wailsapp/wails/v2/pkg/options/linux"
	"github.com/wailsapp/wails/v2/pkg/options/mac"
	"github.com/wailsapp/wails/v2/pkg/options/windows"
	"github.com/wailsapp/wails/v2/pkg/runtime"
)

//go:embed all:assets
var embedAssets embed.FS

func embeddedAssetsFS() (fs.FS, error) {
	return fs.Sub(embedAssets, "assets")
}

type wailsWindowCtrl struct {
	mu     sync.RWMutex
	ctx    context.Context
	bridge *Bridge
	tray   *TrayState
}

func (w *wailsWindowCtrl) setCtx(ctx context.Context) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.ctx = ctx
}

func (w *wailsWindowCtrl) Show() {
	w.mu.RLock()
	ctx := w.ctx
	w.mu.RUnlock()
	w.tray.Show()
	if ctx != nil {
		runtime.WindowShow(ctx)
	}
}

func (w *wailsWindowCtrl) Hide() {
	w.mu.RLock()
	ctx := w.ctx
	w.mu.RUnlock()
	w.tray.Hide()
	if ctx != nil {
		runtime.WindowHide(ctx)
	}
}

func (w *wailsWindowCtrl) Unminimise() {
	w.mu.RLock()
	ctx := w.ctx
	w.mu.RUnlock()
	w.tray.Unminimise()
	if ctx != nil {
		runtime.WindowUnminimise(ctx)
	}
}

func (w *wailsWindowCtrl) SetAlwaysOnTop(top bool) {
	w.mu.RLock()
	ctx := w.ctx
	w.mu.RUnlock()
	w.tray.SetAlwaysOnTop(top)
	if ctx != nil {
		runtime.WindowSetAlwaysOnTop(ctx, top)
	}
}

func (w *wailsWindowCtrl) EmitEvent(name string, data ...any) {
	w.mu.RLock()
	ctx := w.ctx
	w.mu.RUnlock()
	w.tray.EmitEvent(name, data...)
	if ctx != nil {
		runtime.EventsEmit(ctx, name, data...)
	}
}

func (w *wailsWindowCtrl) Quit() {
	w.mu.RLock()
	ctx := w.ctx
	w.mu.RUnlock()
	w.tray.Quit()
	if ctx != nil {
		runtime.Quit(ctx)
	}
}

func init() {
	appRunner = runWailsShell
}

func runWailsShell(_ context.Context, bridge *Bridge, tray *TrayState) error {
	ctrl := &wailsWindowCtrl{bridge: bridge, tray: tray}
	bridge.SetWindow(ctrl)

	appMenu := menu.NewMenu()
	traySub := appMenu.AddSubmenu("Tone")
	traySub.AddText("Show Workspace", keys.CmdOrCtrl("0"), func(_ *menu.CallbackData) {
		ctrl.Unminimise()
		ctrl.Show()
	})
	traySub.AddSeparator()
	traySub.AddText("Quit and Sign Out", keys.CmdOrCtrl("q"), func(_ *menu.CallbackData) {
		bridge.RequestQuit()
	})

	assetsSub, err := embeddedAssetsFS()
	if err != nil {
		return err
	}
	appIcon := loadAppIconFromFS(embedAssets, toneIconAssetRelPath)

	return wails.Run(&options.App{
		Title:                            "Tone",
		Width:                            1280,
		Height:                           820,
		MinWidth:                         960,
		MinHeight:                        640,
		Frameless:                        true,
		HideWindowOnClose:                true,
		BackgroundColour:                 options.NewRGBA(8, 12, 20, 0),
		EnableDefaultContextMenu:         false,
		EnableFraudulentWebsiteDetection: false,
		LogLevel:                         logger.ERROR,
		LogLevelProduction:               logger.ERROR,
		Debug: options.Debug{
			OpenInspectorOnStartup: false,
		},
		Menu: appMenu,
		AssetServer: &assetserver.Options{
			Assets: assetsSub,
		},
		Mac: &mac.Options{
			TitleBar:             mac.TitleBarHiddenInset(),
			WebviewIsTransparent: true,
			WindowIsTranslucent:  true,
			About: &mac.AboutInfo{
				Title:   "Tone",
				Message: "Tone 企业语音协同工作台",
				Icon:    appIcon,
			},
		},
		Windows: &windows.Options{
			WebviewIsTransparent: true,
			WindowIsTranslucent:  true,
			DisableWindowIcon:    false,
			BackdropType:         windows.Acrylic,
			Theme:                windows.Dark,
		},
		Linux: &linux.Options{
			Icon:                appIcon,
			WindowIsTranslucent: true,
			ProgramName:         "toneapp",
		},
		Bind: []any{bridge},
		OnStartup: func(ctx context.Context) {
			ctrl.setCtx(ctx)
		},
		OnBeforeClose: func(ctx context.Context) bool {
			// Minimize to tray instead of terminating WSS/softphone on window close.
			return bridge.HandleCloseRequest()
		},
		OnShutdown: func(_ context.Context) {
			bridge.ClearSession()
		},
	})
}
