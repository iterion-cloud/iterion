package dslv8

import "github.com/iterion-cloud/iterion/pkg/botsource"

// PlanFiles plans one row as the step does: the files it writes (nil when
// it writes none) and its verdict.
func PlanFiles(row botsource.BotSource) (map[string]string, string, error) {
	p, err := (&Step{}).plan(row, engineFloor())
	if err != nil {
		return nil, "", err
	}
	return p.files, [...]string{"unchanged", "rewrite", "held", "refused"}[p.verdict], nil
}

// Rows are the fixture rows, for the external tests.
func Rows() map[string]botsource.BotSource {
	return map[string]botsource.BotSource{
		"every": everyConstructRow(), "clean": cleanRow(), "loose": looseRow(), "broken": brokenRow(),
	}
}
