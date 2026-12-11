package core

import "errors"

// ErrHelperForkUnavailable reports that a helper fork provider (such as /side
// or /handover) could not open a native session fork before any prompt was
// sent (for example, the backend does not advertise fork support, the parent
// boundary moved, or a transient fork RPC failed). Callers may safely fall
// back to a bounded standalone replay because no prompt or output was emitted.
var ErrHelperForkUnavailable = errors.New("helper session fork unavailable")
