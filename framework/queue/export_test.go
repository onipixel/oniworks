package queue

import "time"

// BackoffForTest exposes the internal backoffFor helper to external tests.
func BackoffForTest(attempt int) time.Duration { return backoffFor(attempt) }
