package memory

// Service is the caller-facing Memory contract (ADR-0009): the
// experience/preferences/history side of Memory & Knowledge.
// Callers (api/compose) depend on this interface only — never on
// Store internals, the on-disk layout, or Dir(). Knowledge
// documents/Wiki/retrieval live behind their own interfaces in
// internal/knowledge/{wiki,retrieval}; the two sides share no
// state and neither imports the other.
type Service interface {
	Read(rel string) (string, error)
	List() ([]IndexEntry, error)
	Search(query string, limit int) ([]IndexEntry, error)
	Write(rel, content, source string) (Version, error)
	Append(rel, text, source string) error
	Delete(rel string) error
	History(rel string) ([]Version, error)
	Reindex() error
	// Candidate queue: model-extracted memories land here and only
	// become memory after human confirmation.
	Extract(text, source string) ([]Candidate, error)
	Candidates() ([]Candidate, error)
	Confirm(id string, force bool) error
	Reject(id string) error
	// Inject selects budget-bounded fragments for a task prompt.
	Inject(task string, budgetTokens int) ([]Fragment, int, error)
	Close() error
}

var _ Service = (*Store)(nil)
