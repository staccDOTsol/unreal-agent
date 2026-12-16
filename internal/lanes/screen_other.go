//go:build !darwin

package lanes

// OtherScreens reports no local displays; lanes can still be fed frames via
// the push endpoint (remote screen, stream capture, tests).
type OtherScreens struct{}

func (OtherScreens) Permission() bool               { return false }
func (OtherScreens) Displays() ([]Display, error)   { return nil, nil }
func (OtherScreens) Capture(uint32) ([]byte, error) { return nil, ErrNoScreen }

// SystemScreens returns the platform screen layer.
func SystemScreens() Screens { return OtherScreens{} }
