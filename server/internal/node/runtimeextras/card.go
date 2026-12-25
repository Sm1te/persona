package runtimeextras

import "time"

// CardWait is how long a runtime's card may wait for an answer: most, or less when the runtime itself waits less
// (interaction.create's timeout_seconds).
func CardWait(seconds int, most time.Duration) time.Duration {
	if asked := time.Duration(seconds) * time.Second; asked > 0 {
		return min(asked, most)
	}
	return most
}
