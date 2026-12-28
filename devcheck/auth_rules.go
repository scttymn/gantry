package devcheck

import (
	"path"
	"regexp"
)

const authTablesGuidance = "a query in app/models writes auth_identities or sessions, or looks a session up by its token, around gantry's auth; read the session with Auth.Session, end it with SignOut, EndSession or EndOtherSessions, check many with LiveSessions, and change an email or password with CreateUser, AddEmail, SetEmail or SetPassword, or document with an exception that this sessions table isn't gantry's"

var authTables = regexp.MustCompile(`(?i)\b(?:INSERT\s+INTO|UPDATE|DELETE\s+FROM)\s+"?(?:auth_identities|sessions)\b|\b(?:FROM|JOIN)\s+"?sessions\b[^;]*\btoken_digest\b`)

func checkAuthTables(s *Source, report func(int, string)) error {
	if path.Dir(s.Path) != "app/models" {
		return nil
	}
	for _, at := range authTables.FindAllStringIndex(s.Text, -1) {
		report(at[0], "")
	}
	return nil
}
