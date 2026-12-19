package devcheck

import (
	"path"
	"regexp"
)

var (
	downMarker  = regexp.MustCompile(`(?m)^-- (migrate:down|\+goose Down)[ \t\r]*$`)
	gooseMarker = regexp.MustCompile(`(?m)^-- \+goose (Up|Down)[ \t\r]*$`)
)

const (
	markersRewrite  = `sed -i.bak -e 's/^-- +goose Up/-- migrate:up/' -e 's/^-- +goose Down/-- migrate:down/' db/migrations/*.sql && rm db/migrations/*.sql.bak`
	markersGuidance = "migration marks its sections with goose's -- +goose Up and -- +goose Down, which a later release stops reading; rewrite every migration's with " + markersRewrite
)

func checkMigrationDown(s *Source, report func(int, string)) error {
	if path.Dir(s.Path) == "db/migrations" && !downMarker.MatchString(s.Text) {
		report(0, "")
	}
	return nil
}

func checkMigrationMarkers(s *Source, report func(int, string)) error {
	if path.Dir(s.Path) != "db/migrations" {
		return nil
	}
	if at := gooseMarker.FindStringIndex(s.Text); at != nil {
		report(at[0], "")
	}
	return nil
}
