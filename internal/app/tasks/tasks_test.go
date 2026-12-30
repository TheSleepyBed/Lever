package tasks_test

// Migration M2: the queued-task title/context edit that used to
// be bare SQL in the API handler, now through app/tasks ->
// task.Service -> storage. Nil fields stay unchanged and
// updated_at is not touched, exactly as the former SQL behaved.

import (
	"path/filepath"
	"testing"
	"time"

	apptasks "lever/internal/app/tasks"
	"lever/internal/infrastructure/storage"
	"lever/internal/model/lease"
	"lever/internal/task/task"
)

func TestUpdateTitleContext(t *testing.T) {
	db, err := storage.Open(filepath.Join(t.TempDir(), "a.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	engine := task.NewService(db, lease.New(db, 5*time.Second), nil, nil, nil, nil, task.Options{})
	created, err := engine.Submit(task.SubmitRequest{
		Role: "operator", Title: "old title", Objective: "do it", Context: "old ctx",
	})
	if err != nil {
		t.Fatal(err)
	}
	svc := &apptasks.Service{Tasks: engine}

	title := "new title"
	if err := svc.UpdateTitleContext(created.ID, &title, nil); err != nil {
		t.Fatal(err)
	}
	got, err := engine.Get(created.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Title != "new title" || got.Context != "old ctx" {
		t.Fatalf("title-only edit = %q/%q", got.Title, got.Context)
	}
	if !got.UpdatedAt.Equal(created.UpdatedAt) {
		t.Fatalf("updated_at moved: %v -> %v (former bare SQL did not touch it)",
			created.UpdatedAt, got.UpdatedAt)
	}

	ctx := "new ctx"
	if err := svc.UpdateTitleContext(created.ID, nil, &ctx); err != nil {
		t.Fatal(err)
	}
	if err := svc.UpdateTitleContext(created.ID, nil, nil); err != nil {
		t.Fatal(err)
	}
	got, err = engine.Get(created.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Title != "new title" || got.Context != "new ctx" {
		t.Fatalf("context edit = %q/%q", got.Title, got.Context)
	}
}
