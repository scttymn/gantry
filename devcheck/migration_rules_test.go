package devcheck

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestMigrationDown(t *testing.T) {
	scan := func(root string) ([]Warning, error) {
		got, err := Scan(root)
		return slices.DeleteFunc(got, func(w Warning) bool { return w.Rule == "comments" }), err
	}
	root := t.TempDir()
	put(t, root, "db/migrations/00001_start.sql", "-- migrate:up\nCREATE TABLE posts (id integer);\n\n-- migrate:down\nDROP TABLE posts;\n")
	put(t, root, "db/migrations/00002_backfill.sql", "-- migrate:up\nUPDATE posts SET id = id;\n\n-- migrate:down\n-- What undoes it. Left empty, the migration can't be rolled back.\n")
	put(t, root, "db/migrations/00003_titles.sql", "-- migrate:up\nALTER TABLE posts ADD COLUMN title text;\n")
	put(t, root, "db/migrations/00004_mentions.sql", "-- migrate:up\n-- the -- migrate:down section is missing\nCREATE TABLE mentions (id integer);\n")
	put(t, root, "app/models/posts.sql", "-- name: Posts :many\nSELECT * FROM posts;\n")
	put(t, root, "db/schema.sql", "CREATE TABLE posts (id integer);\n")
	got, err := scan(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].File != "db/migrations/00003_titles.sql" || got[1].File != "db/migrations/00004_mentions.sql" {
		t.Fatal(got)
	}
	for _, w := range got {
		if w.Rule != "migration-down" || w.Severity != Violation || w.Line != 1 {
			t.Fatal(w)
		}
	}

	put(t, root, ".gantry-check.json", `{"exceptions":[{"rule":"migration-down","file":"db/migrations/00003_titles.sql","reason":"Applied everywhere before Down sections were required (#59)."}]}`)
	got, err = scan(root)
	if err != nil || len(got) != 1 || got[0].File != "db/migrations/00004_mentions.sql" {
		t.Fatal(got, err)
	}
}

func TestMigrationMarkers(t *testing.T) {
	root := t.TempDir()
	gooseStart := "-- +goose Up\nCREATE TABLE posts (id integer);\n\n-- +goose Down\nDROP TABLE posts;\n"
	put(t, root, "db/migrations/00001_start.sql", gooseStart)
	put(t, root, "db/migrations/00002_backfill.sql", "\n-- +goose Up\r\nUPDATE posts SET id = id;\r\n-- +goose Down\r\n")
	put(t, root, "db/migrations/00003_titles.sql", "-- migrate:up\nALTER TABLE posts ADD COLUMN title text;\n-- migrate:down\nALTER TABLE posts DROP COLUMN title;\n")
	put(t, root, "db/migrations/00004_tags.sql", "-- +goose Up\n-- +goose StatementBegin\nCREATE TABLE tags (id integer);\nCREATE INDEX tags_id ON tags (id);\n-- +goose StatementEnd\n-- migrate:down\nDROP TABLE tags;\n")
	put(t, root, "app/models/posts.sql", "-- name: Posts :many\nSELECT * FROM posts;\n")
	got, err := Scan(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || got[0].File != "db/migrations/00001_start.sql" || got[0].Line != 1 || got[1].File != "db/migrations/00002_backfill.sql" || got[1].Line != 2 || got[2].File != "db/migrations/00004_tags.sql" || got[2].Line != 1 {
		t.Fatalf("want an advisory on each of the three goose files, at its first marker, and nothing else (no comments, no migration-down): %+v", got)
	}
	for _, w := range got {
		if w.Rule != "migration-markers" || w.Severity != Advice || !strings.Contains(w.Message, markersRewrite) {
			t.Fatal(w)
		}
	}

	if out, err := exec.Command("sh", "-c", "cd "+root+" && "+markersRewrite).CombinedOutput(); err != nil {
		t.Fatalf("the rewrite it suggests: %v\n%s", err, out)
	}
	if got, err := Scan(root); err != nil || len(got) != 0 {
		t.Fatalf("after the rewrite: %+v, %v", got, err)
	}
	rewritten, _ := os.ReadFile(filepath.Join(root, "db/migrations/00001_start.sql"))
	if want := strings.NewReplacer("-- +goose Up", "-- migrate:up", "-- +goose Down", "-- migrate:down").Replace(gooseStart); string(rewritten) != want {
		t.Fatalf("rewritten:\n%s\nwant:\n%s", rewritten, want)
	}
	tags, _ := os.ReadFile(filepath.Join(root, "db/migrations/00004_tags.sql"))
	if want := "-- migrate:up\nCREATE TABLE tags (id integer);\nCREATE INDEX tags_id ON tags (id);\n-- migrate:down\nDROP TABLE tags;\n"; string(tags) != want {
		t.Fatalf("rewritten:\n%s\nwant:\n%s", tags, want)
	}
	if left, _ := filepath.Glob(filepath.Join(root, "db/migrations/*.bak")); len(left) != 0 {
		t.Fatalf("left behind: %v", left)
	}
}
