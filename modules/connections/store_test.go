package connections

import (
	"errors"
	"github.com/hollis-labs/libs/core/store"
	"path/filepath"
	"reflect"
	"testing"
)

func TestTargetsSurviveRestartAndRejectStaleWriter(t *testing.T) {
	ctx := t.Context()
	cfg := store.Config{Driver: store.DriverSQLite, SQLite: store.SQLiteConfig{Path: filepath.Join(t.TempDir(), "test.db")}}
	open := func() *store.Store {
		db, err := store.Open(ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		return db
	}
	db := open()
	s, err := openTargets(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	v := target{Name: "example", ManifestURL: "https://service.example.test/.well-known/service.json", Audience: "example", Scopes: []string{"read", "write"}, Status: "pending"}
	if err := s.save(ctx, v); err != nil {
		t.Fatal(err)
	}
	if err := s.save(ctx, v); !errors.Is(err, errTargetChanged) {
		t.Fatalf("duplicate insert: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db = open()
	defer func() { _ = db.Close() }()
	s, err = openTargets(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	got, err := s.list(ctx)
	v.Revision = 1
	if err != nil || !reflect.DeepEqual(got, []target{v}) {
		t.Fatalf("reopen: %v %v", got, err)
	}
	v.Status = "disconnected"
	if err := s.save(ctx, v); err != nil {
		t.Fatal(err)
	}
	v.Status = "connected"
	if err := s.save(ctx, v); !errors.Is(err, errTargetChanged) {
		t.Fatalf("stale writer: %v", err)
	}
	got, err = s.list(ctx)
	if err != nil || len(got) != 1 || got[0].Status != "disconnected" {
		t.Fatalf("stale overwrite: %v %v", got, err)
	}
}
