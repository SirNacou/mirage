package main

import (
	"context"
	"embed"
	"log"
	"time"

	"github.com/SirNacou/mirage/apps/desktop/internal/client"
	"github.com/SirNacou/mirage/apps/desktop/internal/state"
	syncpkg "github.com/SirNacou/mirage/apps/desktop/internal/sync"
	"github.com/SirNacou/mirage/apps/desktop/internal/ui"
	"github.com/wailsapp/wails/v3/pkg/application"
)

// Wails uses Go's `embed` package to embed the frontend files into the binary.
// Any files in the frontend/dist folder will be embedded into the binary and
// made available to the frontend.
// See https://pkg.go.dev/embed for more information.

//go:embed all:frontend/dist
var assets embed.FS

func init() {
	// Register a custom event whose associated data type is string.
	// This is not required, but the binding generator will pick up registered events
	// and provide a strongly typed JS/TS API for them.
	application.RegisterEvent[string]("time")
}

// main function serves as the application's entry point. It initializes the application, creates a window,
// and starts a goroutine that emits a time-based event every second. It subsequently runs the application and
// logs any error that might occur.
func main() {
	syncRoot := "./sync-folder"
	rootID := "default"
	serverURL := "http://localhost:8080"

	store, err := state.OpenStore(syncRoot)
	if err != nil {
		log.Fatalf("open state store: %v", err)
	}
	defer store.Close()

	syncClient := client.NewSyncClient(serverURL)
	puller := syncpkg.NewPuller(syncRoot, rootID, syncClient, store)
	pusher := syncpkg.NewPusher(syncRoot, rootID, syncClient, store)
	watcher, err := syncpkg.NewWatcher(syncRoot, syncpkg.WatcherOptions{})
	if err != nil {
		log.Fatalf("create watcher: %v", err)
	}

	syncService := ui.NewSyncService(context.Background(), nil)
	engine := syncpkg.NewEngine(puller, pusher, watcher, syncService.EngineCallbacks())
	syncService.SetEngine(engine)

	if err := syncService.Start(); err != nil {
		log.Fatalf("start sync service: %v", err)
	}
	defer func() {
		_ = syncService.Stop()
	}()

	app := application.New(application.Options{
		Name:        "desktop",
		Description: "A demo of using raw HTML & CSS",
		Services: []application.Service{
			application.NewService(&GreetService{}),
			application.NewService(syncService),
		},
		Assets: application.AssetOptions{
			Handler: application.AssetFileServerFS(assets),
		},
		Mac: application.MacOptions{
			ApplicationShouldTerminateAfterLastWindowClosed: true,
		},
	})

	app.Window.NewWithOptions(application.WebviewWindowOptions{
		Title: "Window 1",
		// Window sized to the golden ratio (1000 / 618 ≈ 1.618).
		Width:  1000,
		Height: 618,
		Mac: application.MacWindow{
			InvisibleTitleBarHeight: 50,
			Backdrop:                application.MacBackdropTranslucent,
			TitleBar:                application.MacTitleBarHiddenInset,
		},
		BackgroundColour: application.NewRGB(6, 7, 15),
		URL:              "/",
	})

	// Create a goroutine that emits an event containing the current time every second.
	// The frontend can listen to this event and update the UI accordingly.
	go func() {
		for {
			now := time.Now().Format(time.RFC1123)
			app.Event.Emit("time", now)
			time.Sleep(time.Second)
		}
	}()

	// Optional: emit sync status periodically or on sync updates so the UI stays live.
	go func() {
		ticker := time.NewTicker(2 * time.Second)
		defer ticker.Stop()
		for range ticker.C {
			app.Event.Emit("sync:status", syncService.Status())
		}
	}()

	// Run the application. This blocks until the application has been exited.
	err = app.Run()
	// If an error occurred while running the application, log it and exit.
	if err != nil {
		log.Fatal(err)
	}
}
