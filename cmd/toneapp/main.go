package main

import (
	"context"
	"flag"
	"io/fs"
	"log"
	"os"
	"os/signal"
	"sync"
	"syscall"
)

const (
	toneIconAssetRelPath = "assets/tone-logo/tone-mark-lime-on-dark-2048.png"
	toneBuildIconRelPath = "build/appicon.png"
	pngMagicHeader       = "\x89PNG\r\n\x1a\n"
)

func isPNGBytes(data []byte) bool {
	return len(data) >= len(pngMagicHeader) && string(data[:len(pngMagicHeader)]) == pngMagicHeader
}

func loadAppIconFromFS(fsys fs.FS, paths ...string) []byte {
	if fsys == nil {
		return nil
	}
	for _, p := range paths {
		if p == "" {
			continue
		}
		data, err := fs.ReadFile(fsys, p)
		if err == nil && isPNGBytes(data) {
			return data
		}
	}
	return nil
}

// WindowCtrl abstracts Wails runtime window and event primitives for desktop and headless tests.
type WindowCtrl interface {
	Show()
	Hide()
	Unminimise()
	SetAlwaysOnTop(top bool)
	EmitEvent(name string, data ...any)
	Quit()
}

// TrayState models native system tray lifecycle keeping WSS and softphone alive when hidden.
type TrayState struct {
	mu           sync.Mutex
	visible      bool
	minimised    bool
	alwaysOnTop  bool
	trayAlive    bool
	wssAlive     bool
	phoneAlive   bool
	events       []string
	quitCh       chan struct{}
	quitOnce     sync.Once
	onQuitLogout func()
}

// NewTrayState creates an initialized desktop window and tray state.
func NewTrayState() *TrayState {
	return &TrayState{
		visible:    true,
		trayAlive:  true,
		wssAlive:   true,
		phoneAlive: true,
		quitCh:     make(chan struct{}),
	}
}

func (t *TrayState) Show() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.visible = true
}

func (t *TrayState) Hide() {
	t.mu.Lock()
	defer t.mu.Unlock()
	// Close-to-tray hides the window while preserving WSS and softphone connections.
	t.visible = false
}

func (t *TrayState) Unminimise() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.minimised = false
}

func (t *TrayState) SetAlwaysOnTop(top bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.alwaysOnTop = top
}

func (t *TrayState) EmitEvent(name string, data ...any) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.events = append(t.events, name)
}

func (t *TrayState) Quit() {
	t.mu.Lock()
	t.wssAlive = false
	t.phoneAlive = false
	t.trayAlive = false
	cb := t.onQuitLogout
	t.mu.Unlock()
	if cb != nil {
		cb()
	}
	t.quitOnce.Do(func() {
		close(t.quitCh)
	})
}

func (t *TrayState) Snapshot() (visible, minimised, alwaysOnTop, trayAlive, wssAlive, phoneAlive bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.visible, t.minimised, t.alwaysOnTop, t.trayAlive, t.wssAlive, t.phoneAlive
}

var appRunner = runHeadlessShell

func runHeadlessShell(ctx context.Context, bridge *Bridge, tray *TrayState) error {
	tray.mu.Lock()
	tray.onQuitLogout = func() {
		bridge.ClearSession()
	}
	tray.mu.Unlock()

	select {
	case <-ctx.Done():
		tray.Quit()
		return nil
	case <-tray.quitCh:
		return nil
	}
}

func main() {
	var vdiSealPath string
	flag.StringVar(&vdiSealPath, "vdi-seal", "", "path to 0600 vdi_pool.seal for VDI mode")
	flag.Parse()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	tray := NewTrayState()
	bridge, err := NewBridge(BridgeConfig{
		VDISealPath: vdiSealPath,
		Window:      tray,
	})
	if err != nil {
		log.Fatalf("toneapp init failed: %v", err)
	}
	defer bridge.Close()

	go bridge.idle.Run(ctx)

	if err := appRunner(ctx, bridge, tray); err != nil {
		log.Fatalf("toneapp exit error: %v", err)
	}
}
