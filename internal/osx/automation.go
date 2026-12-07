package osx

/*
#cgo LDFLAGS: -framework CoreServices
#include <CoreServices/CoreServices.h>
#include <string.h>

// landlineAutomation asks macOS whether this program may send Apple events to the app with this bundle id.
// askUserIfNeeded is false: macOS answers from its saved decision and never shows a dialog.
static int landlineAutomation(const char *bundle) {
	AEAddressDesc target;
	OSErr e = AECreateDesc(typeApplicationBundleID, bundle, strlen(bundle), &target);
	if (e != noErr) return (int)e;
	OSStatus s = AEDeterminePermissionToAutomateTarget(&target, typeWildCard, typeWildCard, false);
	AEDisposeDesc(&target);
	return (int)s;
}
*/
import "C"

import "unsafe"

// Answers of AutomationLive.
const (
	AutomationYes       = "allowed"   // macOS has a saved Allow for this program
	AutomationNo        = "denied"    // the user refused, or turned it off in System Settings
	AutomationUndecided = "undecided" // no saved decision: the next real call makes macOS ask
	AutomationUnknown   = "unknown"   // macOS could not answer (Messages is not running), or this is a test instance
)

// AutomationLive asks macOS itself, now, whether this program may control Messages. It shows no dialog and
// sends no event to Messages. macOS answers only while Messages runs. A test instance never asks: it is not
// the installed program, so the answer would be about the terminal that started it.
func AutomationLive() string {
	if testInstance() {
		return AutomationUnknown
	}
	id := C.CString("com.apple.MobileSMS")
	defer C.free(unsafe.Pointer(id))
	switch int(C.landlineAutomation(id)) {
	case 0:
		return AutomationYes
	case -1743: // errAEEventNotPermitted
		return AutomationNo
	case -1744: // errAEEventWouldRequireUserConsent
		return AutomationUndecided
	}
	return AutomationUnknown // -600 procNotFound and everything else
}
