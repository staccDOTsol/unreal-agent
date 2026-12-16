package lanes

import "errors"

// Display is one screen the lane manager can see. Width/Height are points
// (what CGDisplayBounds reports); PixelWidth/PixelHeight are the captured
// image size.
type Display struct {
	ID          uint32 `json:"id"`
	Name        string `json:"name"`
	X           int    `json:"x"`
	Y           int    `json:"y"`
	Width       int    `json:"width"`
	Height      int    `json:"height"`
	PixelWidth  int    `json:"pixel_width"`
	PixelHeight int    `json:"pixel_height"`
	Main        bool   `json:"main"`
	Online      bool   `json:"online"`
}

// Screens is the platform screen layer. The darwin build implements it with
// CoreGraphics; other platforms report no displays but still accept pushed
// frames from a remote or virtual screen.
type Screens interface {
	Displays() ([]Display, error)
	Capture(displayID uint32) ([]byte, error)
	Permission() bool
}

// ErrNoPermission means the OS denied screen capture.
var ErrNoPermission = errors.New("screen capture permission not granted")

// ErrNoDisplays means the platform layer found no screens.
var ErrNoDisplays = errors.New("no displays available")

// ErrNoScreen means this build cannot capture screens itself.
var ErrNoScreen = errors.New("screen capture not supported on this platform")
