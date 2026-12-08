package main

import (
	"Loom/pkg/core"
	"Loom/pkg/db"
	"Loom/pkg/models"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
)

func TestConfiguredProvidersWaitsEvenBeforeStartupCallback(t *testing.T) {
	previous := db.DB
	db.DB = nil
	t.Cleanup(func() { db.DB = previous })
	app := NewApp()
	type result struct {
		providers []core.ProviderInfo
		err       error
	}
	done := make(chan result, 1)
	go func() {
		providers, err := app.GetConfiguredProviders()
		done <- result{providers, err}
	}()
	select {
	case got := <-done:
		t.Fatalf("returned before startup callback: %+v", got)
	case <-time.After(50 * time.Millisecond):
	}
	database, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, err := database.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	if err := database.AutoMigrate(&models.ProviderConfiguration{}); err != nil {
		t.Fatal(err)
	}
	config := models.ProviderConfiguration{
		ProviderID: "example", InstanceID: "example-1", InstanceName: "Work", ConfigJSON: `{}`,
	}
	if err := db.Transaction(database, func(tx *gorm.DB) error {
		row := config
		return tx.Create(&row).Error
	}); err != nil {
		t.Fatal(err)
	}
	db.DB = database
	app.providerManager = core.NewProviderManager()
	close(app.providerRestoreReady)
	select {
	case got := <-done:
		if got.err != nil || len(got.providers) != 1 || got.providers[0].InstanceID != config.InstanceID {
			t.Fatalf("persisted provider missing after startup: %+v", got)
		}
	case <-time.After(time.Second):
		t.Fatal("configured providers did not resume after local restoration")
	}
}

func TestAvailableProvidersWaitsForLocalRestore(t *testing.T) {
	app := NewApp()
	type result struct {
		providers []core.ProviderInfo
		err       error
	}
	done := make(chan result, 1)
	go func() {
		providers, err := app.GetAvailableProviders()
		done <- result{providers, err}
	}()
	select {
	case got := <-done:
		t.Fatalf("returned before providers were registered: %+v", got)
	case <-time.After(50 * time.Millisecond):
	}
	app.providerManager = core.NewProviderManager()
	app.providerManager.RegisterProvider("example", core.ProviderInfo{ID: "example"}, nil)
	close(app.providerRestoreReady)
	select {
	case got := <-done:
		if got.err != nil || len(got.providers) != 1 || got.providers[0].ID != "example" {
			t.Fatalf("registered provider missing after startup: %+v", got)
		}
	case <-time.After(time.Second):
		t.Fatal("available providers did not resume after local restoration")
	}
}

func TestSidebarReadsWaitForDatabasePublication(t *testing.T) {
	readers := map[string]func(*App) error{
		"contacts":        func(app *App) error { _, err := app.GetMetaContacts(); return err },
		"contact changes": func(app *App) error { _, err := app.GetMetaContactChanges(""); return err },
		"message counts":  func(app *App) error { _, err := app.GetAllMessageCounts(); return err },
		"last messages":   func(app *App) error { _, err := app.GetAllLastMessages(); return err },
		"last timestamps": func(app *App) error { _, err := app.GetAllLastMessageTimestamps(); return err },
	}
	for name, read := range readers {
		t.Run(name, func(t *testing.T) {
			previous := db.DB
			db.DB = nil
			t.Cleanup(func() { db.DB = previous })
			app := NewApp()
			done := make(chan error, 1)
			go func() { done <- read(app) }()
			select {
			case err := <-done:
				t.Fatalf("returned an early empty snapshot: %v", err)
			case <-time.After(50 * time.Millisecond):
			}
			// No provider restoration or network sync is needed for local reads.
			close(app.databaseReady)
			select {
			case <-done:
			case <-time.After(time.Second):
				t.Fatal("local read waited for provider/network restoration")
			}
		})
	}
}
