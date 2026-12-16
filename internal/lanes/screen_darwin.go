//go:build darwin

package lanes

/*
#cgo LDFLAGS: -framework CoreGraphics -framework ImageIO -framework CoreFoundation -framework ApplicationServices -framework CoreServices

#include <CoreGraphics/CoreGraphics.h>
#include <ImageIO/ImageIO.h>
#include <CoreFoundation/CoreFoundation.h>
#include <ApplicationServices/ApplicationServices.h>
#include <stdlib.h>
#include <string.h>
#include <dlfcn.h>

typedef struct {
	uint32_t id;
	int x;
	int y;
	int w;
	int h;
	int pw;
	int ph;
	int main;
	int online;
} cu_display;

static int cu_list_displays(cu_display *out, int max) {
	CGDirectDisplayID ids[64];
	uint32_t count = 0;
	if (CGGetOnlineDisplayList(64, ids, &count) != kCGErrorSuccess) {
		return -1;
	}
	int n = 0;
	for (uint32_t i = 0; i < count && n < max; i++) {
		CGRect b = CGDisplayBounds(ids[i]);
		out[n].id = ids[i];
		out[n].x = (int)b.origin.x;
		out[n].y = (int)b.origin.y;
		out[n].w = (int)b.size.width;
		out[n].h = (int)b.size.height;
		out[n].pw = (int)CGDisplayPixelsWide(ids[i]);
		out[n].ph = (int)CGDisplayPixelsHigh(ids[i]);
		out[n].main = CGDisplayIsMain(ids[i]) ? 1 : 0;
		out[n].online = CGDisplayIsOnline(ids[i]) ? 1 : 0;
		n++;
	}
	return n;
}

static int cu_capture_png(uint32_t display, unsigned char **buf, size_t *len) {
	typedef CGImageRef (*create_fn)(CGDirectDisplayID);
	create_fn create = (create_fn)dlsym(RTLD_DEFAULT, "CGDisplayCreateImage");
	if (!create) {
		return -4;
	}
	CGImageRef image = create((CGDirectDisplayID)display);
	if (!image) {
		return -1;
	}
	CFMutableDataRef data = CFDataCreateMutable(NULL, 0);
	CGImageDestinationRef dest = CGImageDestinationCreateWithData(data, CFSTR("public.png"), 1, NULL);
	if (!dest) {
		CFRelease(data);
		CGImageRelease(image);
		return -2;
	}
	CGImageDestinationAddImage(dest, image, NULL);
	int ok = CGImageDestinationFinalize(dest) ? 0 : -3;
	CFRelease(dest);
	CGImageRelease(image);
	if (ok == 0) {
		*len = (size_t)CFDataGetLength(data);
		*buf = (unsigned char *)malloc(*len);
		if (*buf) {
			memcpy(*buf, CFDataGetBytePtr(data), *len);
		}
	}
	CFRelease(data);
	return ok;
}

static int cu_permission(void) {
	return CGPreflightScreenCaptureAccess() ? 1 : 0;
}
*/
import "C"

import (
	"fmt"
	"unsafe"
)

// DarwinScreens is the CoreGraphics-backed screen layer.
type DarwinScreens struct{}

func (DarwinScreens) Permission() bool {
	return C.cu_permission() == 1
}

func (DarwinScreens) Displays() ([]Display, error) {
	var raw [64]C.cu_display
	n := int(C.cu_list_displays(&raw[0], 64))
	if n < 0 {
		return nil, fmt.Errorf("enumerate displays")
	}
	displays := make([]Display, 0, n)
	for i := 0; i < n; i++ {
		item := raw[i]
		displays = append(displays, Display{
			ID:          uint32(item.id),
			Name:        fmt.Sprintf("Display %d", item.id),
			X:           int(item.x),
			Y:           int(item.y),
			Width:       int(item.w),
			Height:      int(item.h),
			PixelWidth:  int(item.pw),
			PixelHeight: int(item.ph),
			Main:        item.main == 1,
			Online:      item.online == 1,
		})
	}
	return displays, nil
}

func (DarwinScreens) Capture(displayID uint32) ([]byte, error) {
	if !(DarwinScreens{}).Permission() {
		return nil, ErrNoPermission
	}
	var buf *C.uchar
	var length C.size_t
	code := int(C.cu_capture_png(C.uint32_t(displayID), &buf, &length))
	if code != 0 {
		if !(DarwinScreens{}).Permission() {
			return nil, ErrNoPermission
		}
		return nil, fmt.Errorf("capture display %d: code %d", displayID, code)
	}
	if buf == nil {
		return nil, fmt.Errorf("capture display %d: empty image", displayID)
	}
	defer C.free(unsafe.Pointer(buf))
	return C.GoBytes(unsafe.Pointer(buf), C.int(length)), nil
}

// SystemScreens returns the platform screen layer.
func SystemScreens() Screens { return DarwinScreens{} }
