//go:build windows

package command

import (
	"fmt"
	"strings"
	"syscall"
	"unsafe"
)

var (
	confirmUser32   = syscall.NewLazyDLL("user32.dll")
	pConfirmMsgBoxW = confirmUser32.NewProc("MessageBoxW")
)

const (
	mbYesNo       = 0x00000004
	mbIconWarning = 0x00000030
	mbDefButton2  = 0x00000100 // default to "No" so accidental Enter cancels
	mbTopMost     = 0x00040000
	idYes         = 6
)

// confirmShellDefault shows an explicit Windows confirmation dialog with the
// exact command and reason. Default selection is No.
func confirmShellDefault(script, reason string) bool {
	shown := strings.TrimSpace(script)
	if len(shown) > 600 {
		shown = shown[:600] + "\n... (truncated)"
	}
	body := fmt.Sprintf(
		"OpenDive wants to run a potentially irreversible or sensitive PowerShell command.\n\nReason: %s\n\nCommand:\n%s\n\nAllow this command to run?",
		reason, shown,
	)
	title, _ := syscall.UTF16PtrFromString("OpenDive - Confirm Shell Command")
	text, _ := syscall.UTF16PtrFromString(body)
	r, _, _ := pConfirmMsgBoxW.Call(0, uintptr(unsafe.Pointer(text)), uintptr(unsafe.Pointer(title)), mbYesNo|mbIconWarning|mbDefButton2|mbTopMost)
	return r == idYes
}
