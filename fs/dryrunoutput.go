package fs

// DryRunOutput describes how skipped items are reported when using --dry-run.
type DryRunOutput = Enum[dryRunOutputChoices]

// DryRunOutput constants
const (
	// DryRunOutputLog logs each skipped item at NOTICE level.
	DryRunOutputLog DryRunOutput = iota
	// DryRunOutputList prints compact size, action and path lines to stdout and logs details at DEBUG level.
	DryRunOutputList
	// DryRunOutputNone suppresses per item output and logs details at DEBUG level only.
	DryRunOutputNone
)

type dryRunOutputChoices struct{}

func (dryRunOutputChoices) Choices() []string {
	return []string{
		DryRunOutputLog:  "LOG",
		DryRunOutputList: "LIST",
		DryRunOutputNone: "NONE",
	}
}
