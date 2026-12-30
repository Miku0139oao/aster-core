package mkcp

import "time"

const (
	// maxSessions bounds the sessions one Listener keeps. Once it is reached the
	// oldest unverified session makes room for a new one; a new session is only
	// refused when every existing session is verified.
	maxSessions = 4096

	// maxUnverifiedSessionsPerSource bounds the unverified sessions of one source
	// IP. Verified sessions are not counted, so a client that keeps many
	// connections open is not affected.
	maxUnverifiedSessionsPerSource = 128

	// unverifiedSessionTimeout is how long an accepted session may stay
	// unverified before it is dropped. A session becomes verified when the layer
	// above writes to it for the first time, or when it clears a read deadline it
	// had set before, which is what inbounds do once authentication succeeded.
	// Dialed connections are verified from the start.
	unverifiedSessionTimeout = 10 * time.Second

	// maxUnverifiedSends bounds how often one ping or terminate command is sent to
	// a peer that is not verified yet. Acknowledgements are bounded by maxAckSends
	// for every peer.
	maxUnverifiedSends = 3

	// minTTI and maxTTI bound Config.TTI, in milliseconds. A value outside of
	// them is raised or lowered to the nearest one; zero selects the default.
	minTTI = 10
	maxTTI = 1000
)
