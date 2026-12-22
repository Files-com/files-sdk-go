package file

import (
	"strings"
	"unicode"

	"github.com/Files-com/files-sdk-go/v3/ignore"
	"github.com/Files-com/files-sdk-go/v3/lib"
)

// setFilters compiles the caller's ignore and include patterns to match names
// the way Files.com compares them, without regard to case or accents. A nil
// ignored selects the default patterns for the operating system. Those match
// exactly, because folding them would leave out ordinary names: the macOS
// pattern "Icon" would match a folder named "icon".
func (r *Job) setFilters(ignored, included []string) error {
	var err error
	if len(included) > 0 {
		if r.Include, err = ignore.New(foldPatterns(included)...); err != nil {
			return err
		}
	}
	r.defaultIgnore = ignored == nil
	if r.defaultIgnore {
		r.Ignore, err = ignore.New()
	} else {
		r.Ignore, err = ignore.New(foldPatterns(ignored)...)
	}
	return err
}

// ignoresPath reports whether the ignore and include patterns leave out the
// file at path. The path is relative to the folder being transferred, as in a
// .gitignore, so "." is that folder itself, which the patterns never leave out.
func (r *Job) ignoresPath(path string) bool {
	if path == "." {
		return false
	}
	folded := lib.FoldForComparison(path)
	ignorePath := folded
	if r.defaultIgnore {
		ignorePath = path
	}
	// if the ignore matches, or the include doesn't match, we skip the file
	return (r.Ignore != nil && r.Ignore.MatchesPath(ignorePath)) || (r.Include != nil && !r.Include.MatchesPath(folded))
}

func foldPatterns(patterns []string) []string {
	folded := make([]string, len(patterns))
	for i, pattern := range patterns {
		folded[i] = foldPattern(pattern)
	}
	return folded
}

// foldPattern folds a pattern for matching against folded paths. A backslash
// before a letter or digit is dropped, because it stands for that character in
// a .gitignore but can name a character class in the compiled pattern. A
// character such as the full-width "！" folds to one with a meaning in
// patterns, so the result is escaped to keep matching literally.
func foldPattern(pattern string) string {
	var folded strings.Builder
	escaped := false
	for _, char := range pattern {
		if char == '\\' && !escaped {
			escaped = true
			continue
		}
		if escaped && char <= unicode.MaxASCII && !unicode.IsLetter(char) && !unicode.IsDigit(char) {
			folded.WriteByte('\\')
		}
		escaped = false
		for _, replacement := range lib.FoldForComparison(string(char)) {
			if char > unicode.MaxASCII && strings.ContainsRune(`\*[](){}|^$+!#`, replacement) {
				folded.WriteByte('\\')
			}
			folded.WriteRune(replacement)
		}
	}
	if escaped {
		folded.WriteByte('\\')
	}
	return folded.String()
}
