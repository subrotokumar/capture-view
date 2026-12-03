package main

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"

	wailsruntime "github.com/wailsapp/wails/v2/pkg/runtime"
)

var (
	unsafeNameChars = regexp.MustCompile(`[^A-Za-z0-9._-]`)
	allowedExts     = map[string]bool{".webm": true, ".mp4": true, ".png": true}
)

// Recording identifies an open recording file for the frontend.
type Recording struct {
	ID   string `json:"id"`
	Path string `json:"path"`
}

type openFile struct {
	file *os.File
	path string
}

// App holds state shared with the frontend through the Wails bindings.
// Every exported method is callable from JavaScript as window.go.main.App.<Method>.
type App struct {
	ctx        context.Context
	mu         sync.Mutex
	files      map[string]*openFile
	nextID     int
	fullscreen bool
}

func NewApp() *App {
	return &App{files: make(map[string]*openFile)}
}

func (a *App) startup(ctx context.Context) {
	a.ctx = ctx
}

func (a *App) shutdown(ctx context.Context) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for id, entry := range a.files {
		entry.file.Close()
		delete(a.files, id)
	}
}

// OutputDir returns the folder where recordings and snapshots are written.
func (a *App) OutputDir() (string, error) {
	return captureDir()
}

// OpenOutputDir shows the output folder in the system file manager.
func (a *App) OpenOutputDir() error {
	dir, err := captureDir()
	if err != nil {
		return err
	}
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "windows":
		cmd = exec.Command("explorer", dir)
	case "darwin":
		cmd = exec.Command("open", dir)
	default:
		cmd = exec.Command("xdg-open", dir)
	}
	return cmd.Start()
}

// BeginRecording creates a new file for a recording and returns its handle.
func (a *App) BeginRecording(filename string) (Recording, error) {
	dir, err := captureDir()
	if err != nil {
		return Recording{}, err
	}
	file, path, err := createUnique(dir, sanitizeFilename(filename, ".webm"))
	if err != nil {
		return Recording{}, err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.nextID++
	id := fmt.Sprintf("rec-%d", a.nextID)
	a.files[id] = &openFile{file: file, path: path}
	return Recording{ID: id, Path: path}, nil
}

// WriteChunk appends base64 encoded data to an open recording.
func (a *App) WriteChunk(id string, data string) error {
	raw, err := base64.StdEncoding.DecodeString(data)
	if err != nil {
		return err
	}
	a.mu.Lock()
	entry, ok := a.files[id]
	a.mu.Unlock()
	if !ok {
		return errors.New("unknown recording")
	}
	_, err = entry.file.Write(raw)
	return err
}

// EndRecording closes a recording and returns the final file path.
func (a *App) EndRecording(id string) (string, error) {
	entry, err := a.take(id)
	if err != nil {
		return "", err
	}
	if err := entry.file.Close(); err != nil {
		return entry.path, err
	}
	return entry.path, nil
}

// AbortRecording closes a recording and deletes its file.
func (a *App) AbortRecording(id string) error {
	entry, err := a.take(id)
	if err != nil {
		return err
	}
	entry.file.Close()
	return os.Remove(entry.path)
}

// SaveSnapshot writes a base64 encoded image to the output folder.
func (a *App) SaveSnapshot(filename string, data string) (string, error) {
	raw, err := base64.StdEncoding.DecodeString(data)
	if err != nil {
		return "", err
	}
	dir, err := captureDir()
	if err != nil {
		return "", err
	}
	file, path, err := createUnique(dir, sanitizeFilename(filename, ".png"))
	if err != nil {
		return "", err
	}
	if _, err := file.Write(raw); err != nil {
		file.Close()
		os.Remove(path)
		return "", err
	}
	return path, file.Close()
}

// ToggleFullscreen switches the native window in or out of fullscreen and
// returns the new state.
func (a *App) ToggleFullscreen() bool {
	a.mu.Lock()
	a.fullscreen = !a.fullscreen
	enter := a.fullscreen
	a.mu.Unlock()
	if enter {
		wailsruntime.WindowFullscreen(a.ctx)
	} else {
		wailsruntime.WindowUnfullscreen(a.ctx)
	}
	return enter
}

func (a *App) take(id string) (*openFile, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	entry, ok := a.files[id]
	if !ok {
		return nil, errors.New("unknown recording")
	}
	delete(a.files, id)
	return entry, nil
}

func captureDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	base := home
	if videos := filepath.Join(home, "Videos"); isDir(videos) {
		base = videos
	}
	dir := filepath.Join(base, "CaptureCard")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	return dir, nil
}

func isDir(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

// sanitizeFilename keeps only a plain file name with a known extension so the
// frontend can never write outside the output folder.
func sanitizeFilename(name string, fallbackExt string) string {
	base := unsafeNameChars.ReplaceAllString(filepath.Base(name), "_")
	ext := strings.ToLower(filepath.Ext(base))
	stem := strings.Trim(strings.TrimSuffix(base, filepath.Ext(base)), ".")
	if stem == "" {
		stem = "capture"
	}
	if !allowedExts[ext] {
		ext = fallbackExt
	}
	return stem + ext
}

func createUnique(dir, name string) (*os.File, string, error) {
	ext := filepath.Ext(name)
	stem := strings.TrimSuffix(name, ext)
	for i := 0; i < 1000; i++ {
		candidate := name
		if i > 0 {
			candidate = fmt.Sprintf("%s-%d%s", stem, i, ext)
		}
		path := filepath.Join(dir, candidate)
		file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
		if err == nil {
			return file, path, nil
		}
		if !errors.Is(err, os.ErrExist) {
			return nil, "", err
		}
	}
	return nil, "", errors.New("could not find a free file name")
}
