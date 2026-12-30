package connector

// Result is one post of a fetch Job to the hub's result route: the run and exactly one of an
// item, the end of a whole fetch with the number of items posted, or the reason of a failure.
// The fetch Job writes it and the index process reads it, so both use this one type.
type Result struct {
	Run      string          `json:"run"`
	Item     *ResultItem     `json:"item,omitempty"`
	Complete *ResultComplete `json:"complete,omitempty"`
	Failed   *ResultFailed   `json:"failed,omitempty"`
}

// ResultItem is one fetched text file: its path in the repository and its content.
type ResultItem struct {
	Path    string `json:"path"`
	Content []byte `json:"content"`
}

// ResultComplete ends a fetch that read the whole tree: Count items were posted.
type ResultComplete struct {
	Count int `json:"count"`
}

// ResultFailed ends a fetch that failed, with the rule or class of answer that stopped it.
type ResultFailed struct {
	Reason string `json:"reason"`
}

// Kinds returns how many of Item, Complete and Failed the post holds; a valid post holds one.
func (r Result) Kinds() int {
	n := 0
	for _, set := range []bool{r.Item != nil, r.Complete != nil, r.Failed != nil} {
		if set {
			n++
		}
	}
	return n
}
