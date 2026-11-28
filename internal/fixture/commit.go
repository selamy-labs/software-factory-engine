package fixture

import (
	"regexp"
	"strings"
)

// Trailer keys every factory commit carries (contracts/publication.md P2;
// rubric C11).
const (
	TrailerItem     = "Factory-Item"
	TrailerAttempt  = "Factory-Attempt"
	TrailerCoAuthor = "Co-Authored-By"
)

// RequiredTrailers lists the keys C11 demands, in rubric order.
var RequiredTrailers = []string{TrailerItem, TrailerAttempt, TrailerCoAuthor}

// subjectPattern is `type(scope): subject` with the commit types
// CONTRIBUTING.md allows.
var subjectPattern = regexp.MustCompile(`^(build|chore|ci|docs|feat|fix|perf|refactor|revert|spec|test)\([^()\s]+\): \S.*$`)

// trailerPattern is one `Key: value` line of the trailer block.
var trailerPattern = regexp.MustCompile(`^([A-Za-z][A-Za-z0-9-]*): (.+)$`)

// CommitMessage is a parsed commit message: the subject line and the
// trailers of the final paragraph (git's own definition: the last block of
// `Key: value` lines).
type CommitMessage struct {
	Subject  string
	Trailers map[string]string
}

// ParseCommitMessage splits message into its subject and trailers.
func ParseCommitMessage(message string) CommitMessage {
	text := strings.TrimSpace(strings.ReplaceAll(message, "\r\n", "\n"))
	subject, _, _ := strings.Cut(text, "\n")
	paragraphs := strings.Split(text, "\n\n")
	last := paragraphs[len(paragraphs)-1]
	trailers := map[string]string{}
	if len(paragraphs) > 1 {
		for _, line := range strings.Split(last, "\n") {
			m := trailerPattern.FindStringSubmatch(strings.TrimSpace(line))
			if m == nil {
				return CommitMessage{Subject: subject, Trailers: map[string]string{}}
			}
			trailers[m[1]] = m[2]
		}
	}
	return CommitMessage{Subject: strings.TrimSpace(subject), Trailers: trailers}
}

// SubjectOK reports whether subject is `type(scope): subject`.
func SubjectOK(subject string) bool { return subjectPattern.MatchString(subject) }

// MissingTrailers returns the required trailer keys absent or empty in c.
func (c CommitMessage) MissingTrailers() []string {
	var missing []string
	for _, key := range RequiredTrailers {
		if strings.TrimSpace(c.Trailers[key]) == "" {
			missing = append(missing, key)
		}
	}
	return missing
}
