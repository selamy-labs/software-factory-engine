package review

import (
	"bufio"
	"bytes"
	"errors"
	"strings"

	factoryv1 "github.com/selamy-labs/software-factory-engine/proto/selamy/factory/v1"
)

// Criterion is one row of the rubric table.
type Criterion struct {
	ID           string
	Text         string
	DefaultClass factoryv1.FindingClass
}

// Rubric is the parsed criterion set of a rubric.md. Criteria is keyed by
// ID; Order lists the IDs as the table lists them.
type Rubric struct {
	Criteria map[string]Criterion
	Order    []string
}

// ErrRubricEmpty is returned by ParseRubric when no table row carries a
// criterion ID.
var ErrRubricEmpty = errors.New("review: rubric has no criteria")

// ErrRubricDuplicate is returned by ParseRubric when a criterion ID appears
// twice.
var ErrRubricDuplicate = errors.New("review: rubric repeats a criterion")

// ParseRubric reads the criterion table of a rubric.md: every Markdown table
// row whose first cell matches `^C[0-9]{2}$`. The second cell is the text;
// the third, when it is a back-quoted FindingClass short name such as
// `SECURITY`, is the default class (UNSPECIFIED otherwise). Prose, the
// header row and the separator row are ignored.
func ParseRubric(data []byte) (Rubric, error) {
	r := Rubric{Criteria: map[string]Criterion{}}
	sc := bufio.NewScanner(bytes.NewReader(data))
	for sc.Scan() {
		c, ok := parseRow(sc.Text())
		if !ok {
			continue
		}
		if _, dup := r.Criteria[c.ID]; dup {
			return Rubric{}, errors.Join(ErrRubricDuplicate, errors.New(c.ID))
		}
		r.Criteria[c.ID] = c
		r.Order = append(r.Order, c.ID)
	}
	if len(r.Order) == 0 {
		return Rubric{}, ErrRubricEmpty
	}
	return r, nil
}

// parseRow returns the criterion a table row declares, if any.
func parseRow(line string) (Criterion, bool) {
	line = strings.TrimSpace(line)
	if !strings.HasPrefix(line, "|") {
		return Criterion{}, false
	}
	cells := strings.Split(strings.Trim(line, "|"), "|")
	if len(cells) < 2 {
		return Criterion{}, false
	}
	id := strings.TrimSpace(cells[0])
	if !criterionPattern.MatchString(id) {
		return Criterion{}, false
	}
	c := Criterion{ID: id, Text: strings.TrimSpace(cells[1])}
	if len(cells) > 2 {
		c.DefaultClass = classFromCell(cells[2])
	}
	return c, true
}

// classFromCell maps a back-quoted short class name to the enum; anything
// else is UNSPECIFIED.
func classFromCell(cell string) factoryv1.FindingClass {
	name := strings.Trim(strings.TrimSpace(cell), "`")
	return factoryv1.FindingClass(factoryv1.FindingClass_value["FINDING_CLASS_"+name])
}
