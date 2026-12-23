// Package tray is the Dock and menu-bar icons, the menu, the global hotkeys,
// and the field over the Mainplane mark where the user types an instruction. It
// owns the app's main thread.
package tray

/*
#cgo CFLAGS: -x objective-c -fobjc-arc
#cgo LDFLAGS: -framework AppKit -framework Carbon -framework ApplicationServices
#include <stdlib.h>
void od_tray_run(const char *svg);
void od_tray_toggle_listen(void);
void od_tray_open_typing(void);
void od_tray_menu(void);
int od_grants(void);
void od_tray_ready(void);
*/
import "C"

import (
	"runtime"

	"github.com/Alezander9/OpenDive/overlay"
)

func init() { runtime.LockOSThread() } // AppKit runs on the main thread

// Menu is what the user can do from the tray and the hotkeys:
// ctrl+opt+space toggles listening (cmd+d in the field too), ctrl+space or
// ctrl+opt+return opens the typing field, whose stop button calls Stop.
type Menu struct {
	Type        func(text string)
	Stop        func()
	Listen      func(on bool)
	Clear       func()
	Quit        func()
	Model       string
	SwitchModel func(modelID string)
	OpenLog     func()
}

var menu Menu

// Run shows the tray, runs main in a goroutine and the app on this thread. It
// does not return.
func Run(m Menu, main func()) {
	menu = m
	go main()
	C.od_tray_run(C.CString(overlay.MarkSVG))
}

// ToggleListen turns listening on or off, as the menu does.
func ToggleListen() { C.od_tray_toggle_listen() }

// OpenTyping opens the typing field, as ctrl+opt+return does.
func OpenTyping() { C.od_tray_open_typing() }

// Grants asks for the permissions OpenDive needs, one at a time, and waits for
// them. It is false when the user quits instead.
func Grants() bool { return C.od_grants() != 0 }

// Ready turns on the hotkeys and the menu; before it only Quit works.
func Ready() { C.od_tray_ready() }

// PopMenu shows the tray's menu at the pointer.
func PopMenu() { C.od_tray_menu() }

//export odStop
func odStop() { go menu.Stop() }

//export odTyped
func odTyped(c *C.char) { menu.Type(C.GoString(c)) }

//export odListen
func odListen(on C.int) { menu.Listen(on != 0) }

//export odClear
func odClear() { menu.Clear() }

//export odQuit
func odQuit() { menu.Quit() }
