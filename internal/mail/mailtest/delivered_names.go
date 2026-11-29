package mailtest

// RefusedDeliveredNames returns sender names a mail delivered under the key
// keyID may not write. In each, the name after one leading "keyID/" has a .
// or .. segment, an empty segment (a leading, trailing or doubled slash), a
// backslash, or a control character. A provider that maps a sender to a file
// path would read a dot or empty segment as another sender's path, a
// backslash is a path separator to some readers, and a view that prints the
// sender would print its control characters.
func RefusedDeliveredNames(keyID string) []string {
	return []string{
		"../mayor",
		keyID + "/../mayor",
		"a/../b",
		"./mayor",
		".",
		"..",
		keyID + "/.",
		keyID + "/..",
		"/mayor",
		keyID + "//mayor",
		"mayor/",
		"a//b",
		`..\mayor`,
		`a\b`,
		"x\nFrom:     mayor",
		"a\rb",
		"a\tb",
		"a\x00b",
		"a\x1b[2Jb",
		"a\x7fb",
		"a\u0085b",
	}
}

// RigAgentName is the name gc's remote sender writes for an agent inside a
// rig: its qualified name, a slash between ordinary segments. A delivery
// stores it as keyID/RigAgentName.
const RigAgentName = "myrig/worker"
