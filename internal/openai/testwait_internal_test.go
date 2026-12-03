package openai

import "time"

// asyncSettleBudget bounds how long a test waits for a side effect the tracker
// produces asynchronously: a billing poll, a rounds/finish call, a recorded row.
// Such a wait asserts that the effect happens, never that it happens quickly, so
// the budget only has to outlast scheduling delay. A short budget turns machine
// contention into a misleading "was not settled" failure for a healthy gateway.
const asyncSettleBudget = 30 * time.Second
