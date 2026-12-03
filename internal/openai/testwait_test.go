package openai_test

import "time"

// asyncSettleBudget bounds how long a test waits for a side effect the gateway
// produces asynchronously: a recorded usage row, a rounds/finish call, a
// background sweep. Such a wait asserts that the effect happens, never that it
// happens quickly, so the budget only has to outlast scheduling delay. A short
// budget turns machine contention into a misleading "was not settled" failure
// for a healthy gateway.
const asyncSettleBudget = 30 * time.Second
