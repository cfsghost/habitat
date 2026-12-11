package environment

// Phases of an Environment (design section 9).
const (
	PhasePending      = "Pending"
	PhaseProvisioning = "Provisioning"
	PhaseRunning      = "Running"
	PhaseStopped      = "Stopped"
	PhaseFailed       = "Failed"
	PhaseDeleting     = "Deleting"
)

// Desired states.
const (
	DesiredRunning = "running"
	DesiredStopped = "stopped"
)

// transitions is the state diagram in design section 9.
var transitions = map[string][]string{
	PhasePending:      {PhaseProvisioning, PhaseDeleting},
	PhaseProvisioning: {PhaseRunning, PhaseFailed},
	PhaseRunning:      {PhaseStopped, PhaseFailed, PhaseDeleting},
	PhaseStopped:      {PhaseProvisioning, PhaseDeleting},
	PhaseFailed:       {PhaseProvisioning, PhaseDeleting},
	PhaseDeleting:     {},
}

// CanTransition reports whether an Environment may move from one phase to
// another. Staying in the same phase is always allowed.
func CanTransition(from, to string) bool {
	if _, ok := transitions[from]; !ok {
		return false
	}
	if from == to {
		return true
	}
	for _, t := range transitions[from] {
		if t == to {
			return true
		}
	}
	return false
}
