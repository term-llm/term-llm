package session

// notStallGuardNudgeSQL excludes marked stall-guard notices. The marker is
// written as a canonical JSON Part object by PartsJSONForStorage; match its
// type field, not its text, since quoted examples in user text are escaped.
func notStallGuardNudgeSQL(alias string) string {
	return `(` + qualifiedMessageColumn(alias, "role") + ` <> 'user' OR instr(` + qualifiedMessageColumn(alias, "parts") + `, '"Type":"stall_guard_nudge"') = 0)`
}
