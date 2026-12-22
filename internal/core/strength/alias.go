package strength

// before56 is the version each of the claude CLI's short model names stood
// for while the CLI resolved it to 5.5. Haiku has no 5.6.
var before56 = map[string]string{"sonnet": "claude-sonnet-5-5", "opus": "claude-opus-5-5"}

// Before56 is the version a short Claude model name ("sonnet", "claude/opus",
// "claude sonnet (runner)") stood for before Claude 5.6, keeping the effort
// the name carries. ok is false for a name with a version of its own, and for
// any other model.
func Before56(name string) (prior string, ok bool) {
	m := Parse(name, "")
	if m.Major != 0 {
		return "", false
	}
	prior, ok = before56[m.Family]
	if ok && m.Effort != "" {
		prior += "-" + m.Effort
	}
	return prior, ok
}
