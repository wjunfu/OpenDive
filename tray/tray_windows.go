// Package tray is the taskbar button, the notification-area icon, its menu,
// the global hotkeys, and the field over the Mainplane mark where the user
// types an instruction. It owns the app's main thread.
package tray

import (
	"math"
	"runtime"
	"strings"
	"sync/atomic"
	"syscall"
	"unicode/utf16"
	"unsafe"

	"github.com/Alezander9/OpenDive/input"
	"github.com/Alezander9/OpenDive/overlay"
)

func init() { runtime.LockOSThread() } // the tray's window lives on the main thread

// Menu is what the user can do from the tray and the hotkeys:
// ctrl+alt+space toggles listening (ctrl+d in the field too), ctrl+space or
// ctrl+alt+return opens the typing field, whose stop button calls Stop.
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

var ready atomic.Bool // Ready ran

var (
	user32               = syscall.NewLazyDLL("user32.dll")
	gdi32                = syscall.NewLazyDLL("gdi32.dll")
	gdiplus              = syscall.NewLazyDLL("gdiplus.dll")
	pRegisterClass       = user32.NewProc("RegisterClassExW")
	pCreateWindow        = user32.NewProc("CreateWindowExW")
	pDefWindowProc       = user32.NewProc("DefWindowProcW")
	pGetMessage          = user32.NewProc("GetMessageW")
	pTranslateMessage    = user32.NewProc("TranslateMessage")
	pDispatchMessage     = user32.NewProc("DispatchMessageW")
	pPostMessage         = user32.NewProc("PostMessageW")
	pShowWindow          = user32.NewProc("ShowWindow")
	pSetWindowPos        = user32.NewProc("SetWindowPos")
	pUpdateLayeredWindow = user32.NewProc("UpdateLayeredWindow")
	pSetDisplayAffinity  = user32.NewProc("SetWindowDisplayAffinity")
	pSetWindowsHookEx    = user32.NewProc("SetWindowsHookExW")
	pCallNextHookEx      = user32.NewProc("CallNextHookEx")
	pGetAsyncKeyState    = user32.NewProc("GetAsyncKeyState")
	pGetForeground       = user32.NewProc("GetForegroundWindow")
	pCreatePopupMenu     = user32.NewProc("CreatePopupMenu")
	pAppendMenu          = user32.NewProc("AppendMenuW")
	pTrackPopupMenu      = user32.NewProc("TrackPopupMenu")
	pDestroyMenu         = user32.NewProc("DestroyMenu")
	pGetCursorPos        = user32.NewProc("GetCursorPos")
	pCreateIconIndirect  = user32.NewProc("CreateIconIndirect")
	pOpenClipboard       = user32.NewProc("OpenClipboard")
	pCloseClipboard      = user32.NewProc("CloseClipboard")
	pGetClipboardData    = user32.NewProc("GetClipboardData")
	pSendMessage         = user32.NewProc("SendMessageW")
	pSetWinEventHook     = user32.NewProc("SetWinEventHook")
	pGetClassName        = user32.NewProc("GetClassNameW")
	pShellNotifyIcon     = syscall.NewLazyDLL("shell32.dll").NewProc("Shell_NotifyIconW")
	pSHCreateMemStream   = syscall.NewLazyDLL("shlwapi.dll").NewProc("SHCreateMemStream")
	pGlobalLock          = syscall.NewLazyDLL("kernel32.dll").NewProc("GlobalLock")
	pGlobalUnlock        = syscall.NewLazyDLL("kernel32.dll").NewProc("GlobalUnlock")
	pGetModuleHandle     = syscall.NewLazyDLL("kernel32.dll").NewProc("GetModuleHandleW")
	pCreateCompatibleDC  = gdi32.NewProc("CreateCompatibleDC")
	pCreateDIBSection    = gdi32.NewProc("CreateDIBSection")
	pCreateBitmap        = gdi32.NewProc("CreateBitmap")
	pSelectObject        = gdi32.NewProc("SelectObject")
)

const (
	msgIcon   = 0x8000 + iota // WM_APP: the icon's mouse messages
	msgListen                 // toggle listening
	msgTyping                 // open the field
	msgMenu                   // pop the menu at the pointer
)

const (
	fieldW, fieldH = 340.0, 36.0 // points
	markY          = 58.0        // the mark's center (overlay)
)

var t struct {
	hwnd, field uintptr
	button      uintptr // the minimized window behind the taskbar button
	listening   bool
	user        uintptr // the window the user works in: the last active one but ours and the taskbar's
	text        []rune
	s, W        float64 // pixels per point, screen width in points
	g, dc, img  uintptr
	pw, ph      int
}

func wstr(s string) uintptr {
	p, _ := syscall.UTF16PtrFromString(s)
	return uintptr(unsafe.Pointer(p))
}

func gp(name string, a ...uintptr) uintptr {
	r, _, _ := gdiplus.NewProc(name).Call(a...)
	return r
}

func f(x float64) uintptr { return uintptr(math.Float32bits(float32(x))) }

// Run shows the tray, runs main in a goroutine and the message loop on this
// thread. It does not return.
func Run(m Menu, main func()) {
	menu = m
	var tok uintptr
	in := struct {
		ver            uint32
		cb             uintptr
		noThread, noCC int32
	}{ver: 1}
	gp("GdiplusStartup", uintptr(unsafe.Pointer(&tok)), uintptr(unsafe.Pointer(&in)), 0)
	inst, _, _ := pGetModuleHandle.Call(0)
	cls := wstr("OpenDiveTray")
	wc := struct {
		size, style                  uint32
		proc                         uintptr
		clsExtra, wndExtra           int32
		inst, icon, cursor, bg, menu uintptr
		name                         uintptr
		iconSm                       uintptr
	}{size: 80, proc: syscall.NewCallback(wndProc), inst: inst, name: cls}
	wc.cursor, _, _ = user32.NewProc("LoadCursorW").Call(0, 32513) // I-beam
	pRegisterClass.Call(uintptr(unsafe.Pointer(&wc)))
	t.hwnd, _, _ = pCreateWindow.Call(0, cls, wstr("OpenDive"), 0, 0, 0, 0, 0, 0, 0, inst, 0)

	nid := notifyIcon(0x1 | 0x2 | 0x4)                      // MESSAGE, ICON, TIP
	pShellNotifyIcon.Call(0, uintptr(unsafe.Pointer(&nid))) // NIM_ADD

	t.user, _, _ = pGetForeground.Call()
	pSetWinEventHook.Call(3, 3, 0, syscall.NewCallback(activated), 0, 0, 2) // EVENT_SYSTEM_FOREGROUND; OUTOFCONTEXT, SKIPOWNPROCESS
	// The taskbar button is a window that stays minimized. APPWINDOW; CAPTION, SYSMENU, MINIMIZEBOX.
	t.button, _, _ = pCreateWindow.Call(0x40000, cls, wstr("OpenDive"), 0xCA0000, 0, 0, 0, 0, 0, 0, inst, 0)
	pSendMessage.Call(t.button, 0x80, 0, icon(32)) // WM_SETICON: small, big
	pSendMessage.Call(t.button, 0x80, 1, icon(64))
	pShowWindow.Call(t.button, 7) // SHOWMINNOACTIVE: the user's window stays active

	hook := syscall.NewCallback(keyHook)
	if h, _, _ := pSetWindowsHookEx.Call(13, hook, inst, 0); h == 0 {
		println("opendive: no keyboard hook; use the tray icon to type")
	}
	go main()
	var msg [48]byte
	for {
		if r, _, _ := pGetMessage.Call(uintptr(unsafe.Pointer(&msg)), 0, 0, 0); int32(r) <= 0 {
			return
		}
		pTranslateMessage.Call(uintptr(unsafe.Pointer(&msg)))
		pDispatchMessage.Call(uintptr(unsafe.Pointer(&msg)))
	}
}

type nidW struct {
	size             uint32
	hwnd             uintptr
	id, flags, cbMsg uint32
	icon             uintptr
	tip              [128]uint16
	state, stateMask uint32
	info             [256]uint16
	version          uint32
	infoTitle        [64]uint16
	infoFlags        uint32
	guid             [16]byte
	balloon          uintptr
}

func notifyIcon(flags uint32) nidW {
	nid := nidW{hwnd: t.hwnd, id: 1, flags: flags, cbMsg: msgIcon, icon: icon(32)}
	nid.size = uint32(unsafe.Sizeof(nid))
	tip := "OpenDive (ctrl+space types, esc esc stops)"
	if t.listening {
		tip = "OpenDive: listening"
	}
	copy(nid.tip[:127], utf16.Encode([]rune(tip)))
	return nid
}

type iconKey struct {
	n         int
	listening bool
}

var icons = map[iconKey]uintptr{}

// icon is the mark on a white disc of n px, with a blue edge while listening.
func icon(n int) uintptr {
	k := iconKey{n, t.listening}
	if h, ok := icons[k]; ok {
		return h
	}
	var bits, img, g uintptr
	bi := struct {
		size        uint32
		w, h        int32
		planes, bpp uint16
		compr, sz   uint32
		xp, yp      int32
		used, imp   uint32
	}{size: 40, w: int32(n), h: -int32(n), planes: 1, bpp: 32}
	dc, _, _ := pCreateCompatibleDC.Call(0)
	bmp, _, _ := pCreateDIBSection.Call(dc, uintptr(unsafe.Pointer(&bi)), 0, uintptr(unsafe.Pointer(&bits)), 0, 0)
	gp("GdipCreateBitmapFromScan0", uintptr(n), uintptr(n), uintptr(n*4), 0xE200B, bits, uintptr(unsafe.Pointer(&img)))
	gp("GdipGetImageGraphicsContext", img, uintptr(unsafe.Pointer(&g)))
	gp("GdipSetSmoothingMode", g, 4)
	gp("GdipScaleWorldTransform", g, f(float64(n)/32), f(float64(n)/32), 0)
	in := 0.0
	if t.listening {
		fillEllipse(g, 0xFF0A84FF, 0, 0, 32, 32)
		in = 3
	}
	fillEllipse(g, 0xFFFFFFFF, in, in, 32-2*in, 32-2*in)
	var st, mark uintptr
	st, _, _ = pSHCreateMemStream.Call(uintptr(unsafe.Pointer(&overlay.MarkPNG[0])), uintptr(len(overlay.MarkPNG)))
	gp("GdipCreateBitmapFromStream", st, uintptr(unsafe.Pointer(&mark)))
	gp("GdipSetInterpolationMode", g, 7) // high quality bicubic
	gp("GdipDrawImageRect", g, mark, f(5), f(5), f(22), f(22))
	gp("GdipDisposeImage", mark)
	gp("GdipFlush", g, 1)
	gp("GdipDeleteGraphics", g)
	gp("GdipDisposeImage", img)
	mask, _, _ := pCreateBitmap.Call(uintptr(n), uintptr(n), 1, 1, 0)
	ii := struct {
		isIcon     int32
		x, y       uint32
		mask, colr uintptr
	}{isIcon: 1, mask: mask, colr: bmp}
	h, _, _ := pCreateIconIndirect.Call(uintptr(unsafe.Pointer(&ii)))
	icons[k] = h
	return h
}

func fillEllipse(g, col uintptr, x, y, w, h float64) {
	var br uintptr
	gp("GdipCreateSolidFill", col, uintptr(unsafe.Pointer(&br)))
	gp("GdipFillEllipse", g, br, f(x), f(y), f(w), f(h))
	gp("GdipDeleteBrush", br)
}

func fillRect(g, col uintptr, x, y, w, h float64) {
	var br uintptr
	gp("GdipCreateSolidFill", col, uintptr(unsafe.Pointer(&br)))
	gp("GdipFillRectangle", g, br, f(x), f(y), f(w), f(h))
	gp("GdipDeleteBrush", br)
}

var fonts = map[string]uintptr{}

func font(family string, size float64) uintptr {
	k := family + string(rune(size))
	if ft, ok := fonts[k]; ok {
		return ft
	}
	var fam, ft uintptr
	gp("GdipCreateFontFamilyFromName", wstr(family), 0, uintptr(unsafe.Pointer(&fam)))
	gp("GdipCreateFont", fam, f(size), 0, 2, uintptr(unsafe.Pointer(&ft)))
	fonts[k] = ft
	return ft
}

type rectF struct{ X, Y, W, H float32 }

// text draws s in a box, one line, and returns its width.
func text(g uintptr, s, family string, size float64, col uintptr, x, y, w, h float64) float64 {
	var sf, br uintptr
	gp("GdipCreateStringFormat", 0x1000, 0, uintptr(unsafe.Pointer(&sf))) // NoWrap
	r, out := rectF{float32(x), float32(y), float32(w), float32(h)}, rectF{}
	ft := font(family, size)
	gp("GdipMeasureString", g, wstr(s), ^uintptr(0), ft, uintptr(unsafe.Pointer(&r)), sf, uintptr(unsafe.Pointer(&out)), 0, 0)
	gp("GdipCreateSolidFill", col, uintptr(unsafe.Pointer(&br)))
	gp("GdipDrawString", g, wstr(s), ^uintptr(0), ft, uintptr(unsafe.Pointer(&r)), sf, br)
	gp("GdipDeleteBrush", br)
	gp("GdipDeleteStringFormat", sf)
	return float64(out.W)
}

// keyHook takes ctrl+space (open the field) ahead of other apps and the IME
// switch, ctrl+alt+space (listen) and ctrl+alt+return (open the field).
func keyHook(code int32, msg, l uintptr) uintptr {
	k := (*struct {
		vk, scan, flags, time uint32
		extra                 uintptr
	})(unsafe.Pointer(l))
	down := func(vk uintptr) bool { r, _, _ := pGetAsyncKeyState.Call(vk); return r&0x8000 != 0 }
	if code >= 0 && (k.vk == 0x20 || k.vk == 0x0D) && down(0x11) && !down(0x10) && !down(0x5B) && !down(0x5C) {
		alt := down(0x12)
		var post uintptr
		switch {
		case k.vk == 0x20 && !alt:
			post = msgTyping
		case k.vk == 0x20 && alt:
			post = msgListen
		case k.vk == 0x0D && alt:
			post = msgTyping
		}
		if post != 0 {
			if msg == 0x100 || msg == 0x104 {
				pPostMessage.Call(t.hwnd, post, 0, 0)
			}
			return 1
		}
	}
	r, _, _ := pCallNextHookEx.Call(0, uintptr(code), msg, l)
	return r
}

func wndProc(h, m, wp, lp uintptr) uintptr {
	switch {
	case h == t.hwnd && m == msgIcon:
		switch lp & 0xFFFF {
		case 0x0202: // left button up
			openTyping()
		case 0x0205: // right button up
			popMenu()
		}
		return 0
	case h == t.hwnd && m == msgListen:
		toggleListen()
		return 0
	case h == t.hwnd && m == msgTyping:
		openTyping()
		return 0
	case h == t.hwnd && m == msgMenu:
		popMenu()
		return 0
	case h == t.button && (m == 0x13 || m == 0x112 && wp&0xFFF0 == 0xF120): // WM_QUERYOPEN, SC_RESTORE: it stays minimized
		return 0
	case h == t.button && m == 0x06 && wp&0xFFFF != 0: // WM_ACTIVATE, posted: the button takes the keyboard after this
		pPostMessage.Call(t.hwnd, msgTyping, 0, 0)
		return 0
	case h == t.button && m == 0x10: // WM_CLOSE: "Close window"
		menu.Quit()
		return 0
	case h == t.field:
		if r, ok := fieldProc(m, wp, lp); ok {
			return r
		}
	}
	r, _, _ := pDefWindowProc.Call(h, m, wp, lp)
	return r
}

// activated keeps the window the user works in. A click on our icons makes the
// taskbar or its overflow active first; those are not it.
func activated(_, _, h, _, _, _, _ uintptr) uintptr {
	var b [64]uint16
	pGetClassName.Call(h, uintptr(unsafe.Pointer(&b[0])), uintptr(len(b)))
	switch syscall.UTF16ToString(b[:]) {
	case "Shell_TrayWnd", "Shell_SecondaryTrayWnd", "NotifyIconOverflowWindow", "TopLevelWindowForOverflowXamlIsland", "XamlExplorerHostIslandWindow", "ForegroundStaging":
	default:
		t.user = h
	}
	return 0
}

func toggleListen() {
	if !ready.Load() {
		return
	}
	t.listening = !t.listening
	nid := notifyIcon(0x2 | 0x4)
	pShellNotifyIcon.Call(1, uintptr(unsafe.Pointer(&nid))) // NIM_MODIFY
	drawField()
	go menu.Listen(t.listening)
}

func popMenu() {
	m, _, _ := pCreatePopupMenu.Call()
	off, check := uintptr(0), uintptr(0)
	if !ready.Load() {
		off = 0x1 // MF_GRAYED
	}
	if t.listening {
		check = 0x8 // MF_CHECKED
	}
	pAppendMenu.Call(m, off, 1, wstr("Type an instruction  (ctrl+space)"))
	pAppendMenu.Call(m, off|check, 2, wstr("Listening  (ctrl+alt+space)"))
	pAppendMenu.Call(m, off, 3, wstr("Clear drawings"))
	pAppendMenu.Call(m, off, 4, wstr("Stop all tasks  (esc esc)"))
	if menu.SwitchModel != nil || menu.OpenLog != nil {
		pAppendMenu.Call(m, 0x800, 0, 0) // separator
	}
	if menu.SwitchModel != nil {
		cur := strings.ToLower(strings.TrimSpace(menu.Model))
		cgCheck, agyCheck := uintptr(0), uintptr(0)
		if strings.HasPrefix(cur, "chatgpt/") {
			cgCheck = 0x8 // MF_CHECKED
		} else if cur == "agy" || strings.HasPrefix(cur, "agy/") || strings.HasPrefix(cur, "antigravity/") {
			agyCheck = 0x8 // MF_CHECKED
		}
		pAppendMenu.Call(m, cgCheck, 6, wstr("Model: ChatGPT (restart)"))
		pAppendMenu.Call(m, agyCheck, 7, wstr("Model: Antigravity agy (restart)"))
	}
	if menu.OpenLog != nil {
		pAppendMenu.Call(m, 0, 8, wstr("Open log  (~/.opendive/opendive.log)"))
	}
	pAppendMenu.Call(m, 0x800, 0, 0) // separator
	pAppendMenu.Call(m, 0, 5, wstr("Quit OpenDive"))
	var pt [2]int32
	pGetCursorPos.Call(uintptr(unsafe.Pointer(&pt)))
	input.Foreground(t.hwnd)                                                                      // else the menu does not close on a click elsewhere
	id, _, _ := pTrackPopupMenu.Call(m, 0x100|0x80, uintptr(pt[0]), uintptr(pt[1]), 0, t.hwnd, 0) // RETURNCMD, NONOTIFY
	pDestroyMenu.Call(m)
	if fg, _, _ := pGetForeground.Call(); fg == t.hwnd { // not when a click elsewhere closed the menu
		input.Foreground(t.user)
	}
	switch id {
	case 1:
		openTyping()
	case 2:
		toggleListen()
	case 3:
		go menu.Clear()
	case 4:
		go menu.Stop()
	case 5:
		menu.Quit()
	case 6:
		if menu.SwitchModel != nil {
			go menu.SwitchModel("chatgpt/gpt-6.1-terra")
		}
	case 7:
		if menu.SwitchModel != nil {
			go menu.SwitchModel("agy/default")
		}
	case 8:
		if menu.OpenLog != nil {
			go menu.OpenLog()
		}
	}
}

// ToggleListen turns listening on or off, as the menu does.
func ToggleListen() { pPostMessage.Call(t.hwnd, msgListen, 0, 0) }

// OpenTyping opens the typing field, as ctrl+space does.
func OpenTyping() { pPostMessage.Call(t.hwnd, msgTyping, 0, 0) }

// Grants is true: Windows needs no permission grants for capture and input.
func Grants() bool { return true }

// Ready turns on the typing field, listening and the menu; before it only Quit works.
func Ready() { ready.Store(true) }

// PopMenu shows the tray's menu at the pointer.
func PopMenu() { pPostMessage.Call(t.hwnd, msgMenu, 0, 0) }

// openTyping shows a white "Talk or type" field over the mark at the top
// center; Return sends it, Esc or a click elsewhere closes it, and the focus
// goes back to the window the user was in.
func openTyping() {
	if !ready.Load() {
		return
	}
	if t.field == 0 {
		t.s = input.Scale()
		t.W, _ = input.Size()
		t.pw, t.ph = int(math.Ceil(fieldW*t.s)), int(math.Ceil(fieldH*t.s))
		inst, _, _ := pGetModuleHandle.Call(0)
		t.field, _, _ = pCreateWindow.Call(0x80000|0x8|0x80, wstr("OpenDiveTray"), wstr("OpenDive"), 0x80000000, 0, 0, uintptr(t.pw), uintptr(t.ph), 0, 0, inst, 0) // LAYERED, TOPMOST, TOOLWINDOW; WS_POPUP
		pSetDisplayAffinity.Call(t.field, 0x11)                                                                                                                     // WDA_EXCLUDEFROMCAPTURE
		var bits uintptr
		bi := struct {
			size        uint32
			w, h        int32
			planes, bpp uint16
			compr, sz   uint32
			xp, yp      int32
			used, imp   uint32
		}{size: 40, w: int32(t.pw), h: -int32(t.ph), planes: 1, bpp: 32}
		t.dc, _, _ = pCreateCompatibleDC.Call(0)
		bmp, _, _ := pCreateDIBSection.Call(t.dc, uintptr(unsafe.Pointer(&bi)), 0, uintptr(unsafe.Pointer(&bits)), 0, 0)
		pSelectObject.Call(t.dc, bmp)
		gp("GdipCreateBitmapFromScan0", uintptr(t.pw), uintptr(t.ph), uintptr(t.pw*4), 0xE200B, bits, uintptr(unsafe.Pointer(&t.img)))
		gp("GdipGetImageGraphicsContext", t.img, uintptr(unsafe.Pointer(&t.g)))
		gp("GdipSetSmoothingMode", t.g, 4)
		gp("GdipSetTextRenderingHint", t.g, 4)
		gp("GdipScaleWorldTransform", t.g, f(t.s), f(t.s), 0)
	}
	drawField()
	pShowWindow.Call(t.field, 5)
	pSetWindowPos.Call(t.field, ^uintptr(0), 0, 0, 0, 0, 0x1|0x2) // topmost, over the mark
	input.Foreground(t.field)
}

func closeTyping() {
	pShowWindow.Call(t.field, 0)
	t.text = nil
	input.Foreground(t.user)
}

// drawField draws the pill: the text (its end, when long) or the placeholder,
// a caret, the mic (muted or live) and the stop button.
func drawField() {
	if t.field == 0 {
		return
	}
	g := t.g
	gp("GdipGraphicsClear", g, 0)
	var p, br uintptr
	gp("GdipCreatePath", 0, uintptr(unsafe.Pointer(&p)))
	d := fieldH
	gp("GdipAddPathArc", p, f(0.5), f(0.5), f(d-1), f(d-1), f(90), f(180))
	gp("GdipAddPathArc", p, f(fieldW-d+0.5), f(0.5), f(d-1), f(d-1), f(270), f(180))
	gp("GdipClosePathFigure", p)
	gp("GdipCreateSolidFill", 0xFFFFFFFF, uintptr(unsafe.Pointer(&br)))
	gp("GdipFillPath", g, br, p)
	gp("GdipDeleteBrush", br)
	gp("GdipDeletePath", p)
	tw := fieldW - 84
	s := string(t.text)
	if s == "" {
		text(g, "Talk or type", "Segoe UI", 13, 0xFF8E8E93, 16, 9, tw, 20)
		fillRect(g, 0xFF1C1C1E, 16, 10, 1, 17)
	} else {
		r := t.text
		for len(r) > 0 && measure(g, string(r)) > tw-4 {
			r = r[1:]
		}
		w := text(g, string(r), "Segoe UI", 13, 0xFF1C1C1E, 16, 9, tw, 20)
		fillRect(g, 0xFF1C1C1E, 16+w, 10, 1, 17)
	}
	mic := uintptr(0xFF595959)
	mx, my := fieldW-50, fieldH/2 // a mic: capsule, cup, stem; a slash when muted
	fillEllipse(g, mic, mx-3.5, my-8, 7, 7)
	fillRect(g, mic, mx-3.5, my-4.5, 7, 5)
	fillEllipse(g, mic, mx-3.5, my-2, 7, 4.5)
	var pen uintptr
	gp("GdipCreatePen1", mic, f(1.5), 0, uintptr(unsafe.Pointer(&pen)))
	gp("GdipDrawArc", g, pen, f(mx-6), f(my-6), f(12), f(11), f(0), f(180))
	gp("GdipDrawLine", g, pen, f(mx), f(my+5), f(mx), f(my+8))
	if !t.listening {
		gp("GdipDrawLine", g, pen, f(mx-7), f(my-8), f(mx+7), f(my+8))
	}
	gp("GdipDeletePen", pen)
	sx := fieldW - 32 // stop: a dark disc with a white square
	fillEllipse(g, 0xFF121212, sx, 6, 24, 24)
	fillRect(g, 0xFFFFFFFF, sx+8, 14, 8, 8)
	gp("GdipFlush", g, 1)
	pt := [2]int32{int32(math.Round((t.W/2 - fieldW/2) * t.s)), int32(math.Round((markY - fieldH/2) * t.s))}
	sz := [2]int32{int32(t.pw), int32(t.ph)}
	src := [2]int32{}
	blend := uint32(0x01FF0000)
	pUpdateLayeredWindow.Call(t.field, 0, uintptr(unsafe.Pointer(&pt)), uintptr(unsafe.Pointer(&sz)), t.dc, uintptr(unsafe.Pointer(&src)), 0, uintptr(unsafe.Pointer(&blend)), 2)
}

func measure(g uintptr, s string) float64 {
	var sf uintptr
	gp("GdipCreateStringFormat", 0x1000, 0, uintptr(unsafe.Pointer(&sf)))
	r, out := rectF{0, 0, 1e4, 30}, rectF{}
	gp("GdipMeasureString", g, wstr(s), ^uintptr(0), font("Segoe UI", 13), uintptr(unsafe.Pointer(&r)), sf, uintptr(unsafe.Pointer(&out)), 0, 0)
	gp("GdipDeleteStringFormat", sf)
	return float64(out.W)
}

// fieldProc handles the field's keys and clicks.
func fieldProc(m, wp, lp uintptr) (uintptr, bool) {
	ctrl := func() bool { r, _, _ := pGetAsyncKeyState.Call(0x11); return r&0x8000 != 0 }
	switch m {
	case 0x0006: // WM_ACTIVATE
		if wp&0xFFFF == 0 { // a click elsewhere
			pShowWindow.Call(t.field, 0)
			t.text = nil
			return 0, true
		}
		return 0, false // DefWindowProc gives it the keyboard
	case 0x0100: // WM_KEYDOWN
		switch {
		case wp == 0x0D: // return
			s := strings.TrimSpace(string(t.text))
			closeTyping()
			if s != "" {
				go menu.Type(s)
			}
		case wp == 0x1B:
			closeTyping()
		case wp == 'D' && ctrl(): // ctrl+d: voice on or off, as cmd+d in Skydive
			toggleListen()
		case wp == 'V' && ctrl():
			t.text = append(t.text, []rune(strings.ReplaceAll(clipboard(), "\r\n", " "))...)
			drawField()
		case wp == 0x08 && ctrl(): // delete a word
			s := strings.TrimRight(string(t.text), " ")
			t.text = []rune(s[:strings.LastIndex(s, " ")+1])
			drawField()
		case wp == 0x08:
			if len(t.text) > 0 {
				t.text = t.text[:len(t.text)-1]
				drawField()
			}
		}
		return 0, true
	case 0x0102: // WM_CHAR
		if wp >= 0x20 && wp != 0x7F && !ctrl() {
			t.text = append(t.text, rune(wp))
			drawField()
		}
		return 0, true
	case 0x0201: // left button down
		x := float64(int16(lp&0xFFFF)) / t.s
		switch {
		case x >= fieldW-36:
			go menu.Stop()
		case x >= fieldW-62:
			toggleListen()
		}
		return 0, true
	}
	return 0, false
}

func clipboard() string {
	if r, _, _ := pOpenClipboard.Call(t.field); r == 0 {
		return ""
	}
	defer pCloseClipboard.Call()
	h, _, _ := pGetClipboardData.Call(13) // CF_UNICODETEXT
	if h == 0 {
		return ""
	}
	p, _, _ := pGlobalLock.Call(h)
	defer pGlobalUnlock.Call(h)
	var u []uint16
	for i := uintptr(0); ; i += 2 {
		c := *(*uint16)(unsafe.Pointer(p + i))
		if c == 0 {
			break
		}
		u = append(u, c)
	}
	return string(utf16.Decode(u))
}
