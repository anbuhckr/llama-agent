package main

import (
	"context"

	"github.com/wailsapp/wails/v2/pkg/runtime"
)

// App holds the Wails application context and exposes native desktop bindings to the UI.
type App struct {
	ctx context.Context
}

// NewApp creates a new App instance.
func NewApp() *App {
	return &App{}
}

// startup saves the Wails runtime context when the window initializes.
func (a *App) startup(ctx context.Context) {
	a.ctx = ctx
}

// SelectDirectory opens a native OS folder picker dialog and returns the selected path.
func (a *App) SelectDirectory() (string, error) {
	return runtime.OpenDirectoryDialog(a.ctx, runtime.OpenDialogOptions{
		Title: "Select Workspace Folder",
	})
}
