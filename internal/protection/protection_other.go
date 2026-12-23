//go:build !linux && !windows

package protection

type State struct{}

func Set(string) (State, error)   { return State{}, unavailable() }
func Check(string, State) bool    { return false }
func Restore(string, State) error { return unavailable() }
