package serving

import "time"

// The time budget of GET /v1/serving, one for both sides of the question: a
// region's Continuum observer answers it, the application-controller of another
// region asks it. The answering side stops at AnswerBudget and says what it did
// not get to see; the asking side waits AskTimeout, which is longer, so a slow
// check arrives as an answer and is never taken for a region that is silent.
const (
	// AnswerBudget bounds everything the answering side does for one answer. It
	// holds one whole route probe (probeBudget) and leaves time after it.
	AnswerBudget = 8 * time.Second
	// AskTimeout bounds the whole question on the asking side.
	AskTimeout = AnswerBudget + 2*time.Second
	// AskConnectTimeout bounds the connection alone, so that a region that is
	// down is known as fast as before and does not cost the whole AskTimeout.
	AskConnectTimeout = 2 * time.Second
)
