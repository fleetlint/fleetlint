package compose

import (
	"path"
	"regexp"
	"slices"
	"strings"

	"github.com/fleetlint/fleetlint/internal/fix"
)

// versionChoiceRe matches a setup step's input that names a version file and,
// in a comment, what to use when the repository does not have it:
//
//	node-version-file: .nvmrc # or .node-version, package.json /"engines"/; else node-version: "26"
//
// A regular expression behind a file is what its text must match to count.
// Several inputs after `else` are separated by ` | `; `else nothing` drops
// the line.
var versionChoiceRe = regexp.MustCompile(`^(\s*)([\w-]+): (\S+)\s+# or (.*?); else (.*)$`)

// resolveVersions writes the version inputs of a toolchain fragment for the
// project in dir: the first file that exists there, or the fallback. Without
// a repository to look at the first file stands.
func resolveVersions(part string, p fix.Project, dir string) string {
	var out []string
	for _, line := range strings.Split(part, "\n") {
		m := versionChoiceRe.FindStringSubmatch(line)
		if m == nil {
			if dir != "" {
				line = versionFileRe.ReplaceAllString(line, "${1}"+dir+"/${2}")
			}
			out = append(out, line)
			continue
		}
		indent, key, fallback := m[1], m[2], m[5]
		file := path.Join(dir, m[3])
		if p.Read != nil {
			file = versionFile(p, dir, candidates(m[3], m[4]))
		}
		switch {
		case file != "":
			out = append(out, indent+key+": "+file)
		case fallback != "nothing":
			for _, input := range strings.Split(fallback, " | ") {
				out = append(out, indent+input)
			}
		}
	}
	return strings.Join(out, "\n")
}

// candidates are the files of a version choice. The first counts whatever
// it holds, unless the others name it again with an expression.
func candidates(first, others string) []string {
	out := strings.Split(others, ", ")
	if slices.ContainsFunc(out, func(c string) bool { return strings.HasPrefix(c, first+" ") }) {
		return out
	}
	return append([]string{first}, out...)
}

// versionFile is the first candidate in the project's directory or at the
// root; "" when there is none.
func versionFile(p fix.Project, dir string, candidates []string) string {
	dirs := []string{dir}
	if dir != "" {
		dirs = append(dirs, "")
	}
	for _, d := range dirs {
		for _, c := range candidates {
			name, rx, _ := strings.Cut(c, " ")
			text, ok := p.Read(path.Join(d, name))
			if ok && matches(strings.Trim(rx, "/"), text) {
				return path.Join(d, name)
			}
		}
	}
	return ""
}

func matches(rx, text string) bool {
	if rx == "" {
		return true
	}
	re, err := regexp.Compile("(?m)" + rx)
	return err == nil && re.MatchString(text)
}
