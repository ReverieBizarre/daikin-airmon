//go:build windows

package tray

import (
	"fmt"
	"math"
	"os"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"unsafe"
)

var (
	kernel32 = syscall.NewLazyDLL("kernel32.dll")
	user32   = syscall.NewLazyDLL("user32.dll")
	shell32  = syscall.NewLazyDLL("shell32.dll")
	gdi32    = syscall.NewLazyDLL("gdi32.dll")
	advapi32 = syscall.NewLazyDLL("advapi32.dll")

	pCreateMutexW          = kernel32.NewProc("CreateMutexW")
	pGetModuleHandleW      = kernel32.NewProc("GetModuleHandleW")
	pRegisterClassExW      = user32.NewProc("RegisterClassExW")
	pCreateWindowExW       = user32.NewProc("CreateWindowExW")
	pDestroyWindow         = user32.NewProc("DestroyWindow")
	pDefWindowProcW        = user32.NewProc("DefWindowProcW")
	pGetMessageW           = user32.NewProc("GetMessageW")
	pTranslateMessage      = user32.NewProc("TranslateMessage")
	pDispatchMessageW      = user32.NewProc("DispatchMessageW")
	pPostMessageW          = user32.NewProc("PostMessageW")
	pPostQuitMessage       = user32.NewProc("PostQuitMessage")
	pRegisterWindowMessage = user32.NewProc("RegisterWindowMessageW")
	pCreatePopupMenu       = user32.NewProc("CreatePopupMenu")
	pDestroyMenu           = user32.NewProc("DestroyMenu")
	pAppendMenuW           = user32.NewProc("AppendMenuW")
	pTrackPopupMenuEx      = user32.NewProc("TrackPopupMenuEx")
	pGetCursorPos          = user32.NewProc("GetCursorPos")
	pSetForegroundWindow   = user32.NewProc("SetForegroundWindow")
	pCreateIconIndirect    = user32.NewProc("CreateIconIndirect")
	pDestroyIcon           = user32.NewProc("DestroyIcon")

	pShellNotifyIconW = shell32.NewProc("Shell_NotifyIconW")
	pShellExecuteW    = shell32.NewProc("ShellExecuteW")

	pCreateDIBSection = gdi32.NewProc("CreateDIBSection")
	pCreateBitmap     = gdi32.NewProc("CreateBitmap")
	pDeleteObject     = gdi32.NewProc("DeleteObject")

	pRegOpenKeyExW     = advapi32.NewProc("RegOpenKeyExW")
	pRegCreateKeyExW   = advapi32.NewProc("RegCreateKeyExW")
	pRegQueryValueExW  = advapi32.NewProc("RegQueryValueExW")
	pRegSetValueExW    = advapi32.NewProc("RegSetValueExW")
	pRegDeleteValueW   = advapi32.NewProc("RegDeleteValueW")
	pRegCloseKey       = advapi32.NewProc("RegCloseKey")
)

const (
	errorAlreadyExists = 183

	wmDestroy    = 0x0002
	wmCommand    = 0x0111
	wmLButtonUp  = 0x0202
	wmRButtonUp  = 0x0205
	wmLButtonDbl = 0x0203
	wmApp        = 0x8000
	wmTrayIcon   = wmApp + 1
	wmUpdateTray = wmApp + 2
	wmQuitTray   = wmApp + 3

	nimAdd        = 0x00000000
	nimModify     = 0x00000001
	nimDelete     = 0x00000002
	nimSetVersion = 0x00000004

	nifMessage = 0x00000001
	nifIcon    = 0x00000002
	nifTip     = 0x00000004

	mfString    = 0x00000000
	mfChecked   = 0x00000008
	mfGrayed    = 0x00000001
	mfDisabled  = 0x00000002
	mfSeparator = 0x00000800

	tpmRightButton = 0x0002
	tpmBottomAlign = 0x0020
	tpmReturnCmd   = 0x0100

	idOpen      = 1001
	idStatus    = 1002
	idAutostart = 1003
	idFlush     = 1004
	idSync      = 1005
	idQuit      = 1006

	hkeyCurrentUser = uintptr(0x80000001)
	keyRead         = 0x20019
	keySetValue     = 0x0002
	regSZ           = 1
	runKeyPath      = `Software\Microsoft\Windows\CurrentVersion\Run`
	runValueName    = `DaikinAirMon`
)

type guid struct {
	Data1 uint32
	Data2 uint16
	Data3 uint16
	Data4 [8]byte
}

type notifyIconData struct {
	CbSize           uint32
	HWnd             uintptr
	UID              uint32
	UFlags           uint32
	UCallbackMessage uint32
	HIcon            uintptr
	SzTip            [128]uint16
	DwState          uint32
	DwStateMask      uint32
	SzInfo           [256]uint16
	UTimeoutVersion  uint32
	SzInfoTitle      [64]uint16
	DwInfoFlags      uint32
	GuidItem         guid
	HBalloonIcon     uintptr
}

type wndClassExW struct {
	CbSize        uint32
	Style         uint32
	LpfnWndProc   uintptr
	CbClsExtra    int32
	CbWndExtra    int32
	HInstance     uintptr
	HIcon         uintptr
	HCursor       uintptr
	HbrBackground uintptr
	LpszMenuName  *uint16
	LpszClassName *uint16
	HIconSm       uintptr
}

type point struct {
	X int32
	Y int32
}

type msg struct {
	HWnd    uintptr
	Message uint32
	WParam  uintptr
	LParam  uintptr
	Time    uint32
	Pt      point
}

type bitmapInfoHeader struct {
	BiSize          uint32
	BiWidth         int32
	BiHeight        int32
	BiPlanes        uint16
	BiBitCount      uint16
	BiCompression   uint32
	BiSizeImage     uint32
	BiXPelsPerMeter int32
	BiYPelsPerMeter int32
	BiClrUsed       uint32
	BiClrImportant  uint32
}

type iconInfo struct {
	FIcon    int32
	XHotspot uint32
	YHotspot uint32
	HbmMask  uintptr
	HbmColor uintptr
}

var (
	globalTrayMu sync.Mutex
	globalTray   *winTray
)

type winTray struct {
	cb              Callbacks
	hwnd            uintptr
	wmTaskbarCreate uint32
	icons           map[string]uintptr
	curColor        string
	stateMu         sync.RWMutex
	state           State
	readyCh         chan error
	doneCh          chan struct{}
}

// AcquireSingleInstance creates a named mutex. If an instance is already running,
// it opens dashboardURL in the default browser and returns false.
func AcquireSingleInstance(dashboardURL string) bool {
	name, _ := syscall.UTF16PtrFromString(`Local\DaikinAirMonSingleInstance`)
	h, _, err := pCreateMutexW.Call(0, 0, uintptr(unsafe.Pointer(name)))
	if h != 0 && err == syscall.Errno(errorAlreadyExists) {
		openBrowser(dashboardURL)
		return false
	}
	return true
}

// Run starts the Windows tray loop on a dedicated OS thread and blocks until Exit.
func Run(cb Callbacks, onReady func(Controller)) error {
	wt := &winTray{
		cb:       cb,
		icons:    make(map[string]uintptr),
		curColor: "gray",
		state: State{
			ColorKey:   "gray",
			Tooltip:    "大金空气监控 · 启动中",
			StatusLine: "状态: 正在连接传感器...",
		},
		readyCh: make(chan error, 1),
		doneCh:  make(chan struct{}),
	}

	globalTrayMu.Lock()
	globalTray = wt
	globalTrayMu.Unlock()

	go wt.loop()
	if err := <-wt.readyCh; err != nil {
		return err
	}
	if onReady != nil {
		onReady(wt)
	}
	<-wt.doneCh
	return nil
}

func (w *winTray) Update(st State) {
	if st.ColorKey == "" {
		st.ColorKey = "gray"
	}
	w.stateMu.Lock()
	w.state = st
	w.stateMu.Unlock()
	if w.hwnd != 0 {
		_, _, _ = pPostMessageW.Call(w.hwnd, wmUpdateTray, 0, 0)
	}
}

func (w *winTray) Stop() {
	if w.hwnd != 0 {
		_, _, _ = pPostMessageW.Call(w.hwnd, wmQuitTray, 0, 0)
	}
}

func (w *winTray) loop() {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	defer close(w.doneCh)

	hInst, _, _ := pGetModuleHandleW.Call(0)
	clsName, _ := syscall.UTF16PtrFromString("DaikinAirMonTrayClass")
	tbMsgName, _ := syscall.UTF16PtrFromString("TaskbarCreated")
	tbMsg, _, _ := pRegisterWindowMessage.Call(uintptr(unsafe.Pointer(tbMsgName)))
	w.wmTaskbarCreate = uint32(tbMsg)

	wc := wndClassExW{
		CbSize:        uint32(unsafe.Sizeof(wndClassExW{})),
		LpfnWndProc:   syscall.NewCallback(wndProc),
		HInstance:     hInst,
		LpszClassName: clsName,
	}
	_, _, _ = pRegisterClassExW.Call(uintptr(unsafe.Pointer(&wc)))

	winName, _ := syscall.UTF16PtrFromString("DaikinAirMonTray")
	hwnd, _, err := pCreateWindowExW.Call(
		0,
		uintptr(unsafe.Pointer(clsName)),
		uintptr(unsafe.Pointer(winName)),
		0, 0, 0, 0, 0,
		0, 0, hInst, 0,
	)
	if hwnd == 0 {
		w.readyCh <- fmt.Errorf("CreateWindowExW failed: %v", err)
		return
	}
	w.hwnd = hwnd

	// Pre-create the 4 status icons once (zero GDI churn on poll updates).
	w.icons["green"] = createCircleIcon(0x10, 0xB9, 0x81)
	w.icons["amber"] = createCircleIcon(0xF5, 0x9E, 0x0B)
	w.icons["red"] = createCircleIcon(0xEF, 0x44, 0x44)
	w.icons["gray"] = createCircleIcon(0x94, 0xA3, 0xB8)

	if ok := w.notifyIcon(nimAdd); !ok {
		w.cleanupGDI()
		_, _, _ = pDestroyWindow.Call(hwnd)
		w.readyCh <- fmt.Errorf("Shell_NotifyIconW NIM_ADD failed")
		return
	}
	w.readyCh <- nil

	var m msg
	for {
		ret, _, _ := pGetMessageW.Call(uintptr(unsafe.Pointer(&m)), 0, 0, 0)
		if int32(ret) <= 0 {
			break
		}
		_, _, _ = pTranslateMessage.Call(uintptr(unsafe.Pointer(&m)))
		_, _, _ = pDispatchMessageW.Call(uintptr(unsafe.Pointer(&m)))
	}

	w.notifyIcon(nimDelete)
	w.cleanupGDI()
	if w.cb.OnQuit != nil {
		w.cb.OnQuit()
	}
}

func (w *winTray) cleanupGDI() {
	for _, h := range w.icons {
		if h != 0 {
			_, _, _ = pDestroyIcon.Call(h)
		}
	}
	w.icons = nil
}

func (w *winTray) notifyIcon(action uint32) bool {
	w.stateMu.RLock()
	st := w.state
	w.stateMu.RUnlock()

	hIcon := w.icons[st.ColorKey]
	if hIcon == 0 {
		hIcon = w.icons["gray"]
	}

	var nid notifyIconData
	nid.CbSize = uint32(unsafe.Sizeof(nid))
	nid.HWnd = w.hwnd
	nid.UID = 1
	nid.UFlags = nifMessage | nifIcon | nifTip
	nid.UCallbackMessage = wmTrayIcon
	nid.HIcon = hIcon
	copyUTF16(nid.SzTip[:], st.Tooltip)

	r, _, _ := pShellNotifyIconW.Call(uintptr(action), uintptr(unsafe.Pointer(&nid)))
	return r != 0
}

func (w *winTray) showMenu() {
	hMenu, _, _ := pCreatePopupMenu.Call()
	if hMenu == 0 {
		return
	}
	defer pDestroyMenu.Call(hMenu)

	w.stateMu.RLock()
	statusLine := w.state.StatusLine
	w.stateMu.RUnlock()
	if statusLine == "" {
		statusLine = "状态: 运行中"
	}

	appendMenuStr(hMenu, mfString, idOpen, "打开空气看板")
	appendMenuStr(hMenu, mfString|mfDisabled|mfGrayed, idStatus, statusLine)
	_, _, _ = pAppendMenuW.Call(hMenu, mfSeparator, 0, 0)

	autoFlags := uint32(mfString)
	if isAutostartEnabled() {
		autoFlags |= mfChecked
	}
	appendMenuStr(hMenu, uintptr(autoFlags), idAutostart, "开机自启")
	appendMenuStr(hMenu, mfString, idFlush, "立即保存数据")
	appendMenuStr(hMenu, mfString, idSync, "立即同步")
	_, _, _ = pAppendMenuW.Call(hMenu, mfSeparator, 0, 0)
	appendMenuStr(hMenu, mfString, idQuit, "退出")

	var pt point
	_, _, _ = pGetCursorPos.Call(uintptr(unsafe.Pointer(&pt)))
	_, _, _ = pSetForegroundWindow.Call(w.hwnd)
	cmd, _, _ := pTrackPopupMenuEx.Call(
		hMenu,
		tpmRightButton|tpmBottomAlign|tpmReturnCmd,
		uintptr(pt.X),
		uintptr(pt.Y),
		w.hwnd,
		0,
	)
	if cmd != 0 {
		w.handleMenuCmd(uint32(cmd))
	}
}

func (w *winTray) handleMenuCmd(cmd uint32) {
	switch cmd {
	case idOpen:
		openBrowser(w.cb.DashboardURL)
	case idAutostart:
		_ = setAutostartEnabled(!isAutostartEnabled())
	case idFlush:
		if w.cb.OnFlush != nil {
			go w.cb.OnFlush()
		}
	case idSync:
		if w.cb.OnSync != nil {
			go w.cb.OnSync()
		}
	case idQuit:
		_, _, _ = pPostQuitMessage.Call(0)
	}
}

func wndProc(hwnd uintptr, uMsg uint32, wParam, lParam uintptr) uintptr {
	globalTrayMu.Lock()
	wt := globalTray
	globalTrayMu.Unlock()

	if wt != nil && wt.wmTaskbarCreate != 0 && uMsg == wt.wmTaskbarCreate {
		wt.notifyIcon(nimAdd)
		return 0
	}

	switch uMsg {
	case wmUpdateTray:
		if wt != nil {
			wt.notifyIcon(nimModify)
		}
		return 0
	case wmQuitTray:
		_, _, _ = pPostQuitMessage.Call(0)
		return 0
	case wmTrayIcon:
		if wt != nil {
			switch uint32(lParam) {
			case wmLButtonUp, wmLButtonDbl:
				openBrowser(wt.cb.DashboardURL)
			case wmRButtonUp:
				wt.showMenu()
			}
		}
		return 0
	case wmCommand:
		if wt != nil {
			wt.handleMenuCmd(uint32(wParam & 0xffff))
		}
		return 0
	case wmDestroy:
		_, _, _ = pPostQuitMessage.Call(0)
		return 0
	}

	ret, _, _ := pDefWindowProcW.Call(hwnd, uintptr(uMsg), wParam, lParam)
	return ret
}

func createCircleIcon(r, g, b byte) uintptr {
	const size = 16
	bi := bitmapInfoHeader{
		BiSize:        uint32(unsafe.Sizeof(bitmapInfoHeader{})),
		BiWidth:       size,
		BiHeight:      -size,
		BiPlanes:      1,
		BiBitCount:    32,
		BiCompression: 0,
	}
	var bits unsafe.Pointer
	hColor, _, _ := pCreateDIBSection.Call(0, uintptr(unsafe.Pointer(&bi)), 0, uintptr(unsafe.Pointer(&bits)), 0, 0)
	if hColor == 0 || bits == nil {
		return 0
	}
	defer pDeleteObject.Call(hColor)

	pixels := unsafe.Slice((*byte)(bits), size*size*4)
	cx, cy := 7.5, 7.5
	for y := 0; y < size; y++ {
		for x := 0; x < size; x++ {
			dx := float64(x) - cx
			dy := float64(y) - cy
			dist := math.Sqrt(dx*dx + dy*dy)
			idx := (y*size + x) * 4
			if dist <= 6.2 {
				// Crisp colored circle with thin bright inner rim
				alpha := byte(255)
				rr, gg, bb := r, g, b
				if dist > 5.2 {
					alpha = byte(math.Max(0, math.Min(255, (6.2-dist)*255)))
				} else if dist > 4.2 {
					rr = byte(math.Min(255, float64(r)*0.82))
					gg = byte(math.Min(255, float64(g)*0.82))
					bb = byte(math.Min(255, float64(b)*0.82))
				}
				// Premultiplied BGRA
				pixels[idx+0] = byte(uint16(bb) * uint16(alpha) / 255)
				pixels[idx+1] = byte(uint16(gg) * uint16(alpha) / 255)
				pixels[idx+2] = byte(uint16(rr) * uint16(alpha) / 255)
				pixels[idx+3] = alpha
			}
		}
	}

	hMask, _, _ := pCreateBitmap.Call(size, size, 1, 1, 0)
	if hMask == 0 {
		return 0
	}
	defer pDeleteObject.Call(hMask)

	ii := iconInfo{
		FIcon:    1,
		HbmMask:  hMask,
		HbmColor: hColor,
	}
	hIcon, _, _ := pCreateIconIndirect.Call(uintptr(unsafe.Pointer(&ii)))
	return hIcon
}

func appendMenuStr(hMenu, flags, id uintptr, text string) {
	p, _ := syscall.UTF16PtrFromString(text)
	_, _, _ = pAppendMenuW.Call(hMenu, flags, id, uintptr(unsafe.Pointer(p)))
}

func copyUTF16(dst []uint16, s string) {
	u, _ := syscall.UTF16FromString(s)
	max := len(dst) - 1
	if len(u)-1 < max {
		max = len(u) - 1
	}
	if max < 0 {
		max = 0
	}
	copy(dst[:max], u[:max])
	dst[max] = 0
}

func openBrowser(url string) {
	if url == "" {
		return
	}
	verb, _ := syscall.UTF16PtrFromString("open")
	target, _ := syscall.UTF16PtrFromString(url)
	_, _, _ = pShellExecuteW.Call(0, uintptr(unsafe.Pointer(verb)), uintptr(unsafe.Pointer(target)), 0, 0, 1)
}

func isAutostartEnabled() bool {
	subKey, _ := syscall.UTF16PtrFromString(runKeyPath)
	var hKey uintptr
	r, _, _ := pRegOpenKeyExW.Call(hkeyCurrentUser, uintptr(unsafe.Pointer(subKey)), 0, keyRead, uintptr(unsafe.Pointer(&hKey)))
	if r != 0 {
		return false
	}
	defer pRegCloseKey.Call(hKey)

	valName, _ := syscall.UTF16PtrFromString(runValueName)
	var typ uint32
	var buf [512]uint16
	sz := uint32(len(buf) * 2)
	r, _, _ = pRegQueryValueExW.Call(hKey, uintptr(unsafe.Pointer(valName)), 0, uintptr(unsafe.Pointer(&typ)), uintptr(unsafe.Pointer(&buf[0])), uintptr(unsafe.Pointer(&sz)))
	if r != 0 {
		return false
	}
	val := syscall.UTF16ToString(buf[:])
	return strings.TrimSpace(val) != ""
}

func setAutostartEnabled(enable bool) error {
	subKey, _ := syscall.UTF16PtrFromString(runKeyPath)
	var hKey uintptr
	r, _, _ := pRegCreateKeyExW.Call(hkeyCurrentUser, uintptr(unsafe.Pointer(subKey)), 0, 0, 0, keySetValue, 0, uintptr(unsafe.Pointer(&hKey)), 0)
	if r != 0 {
		return fmt.Errorf("RegCreateKeyExW failed: %d", r)
	}
	defer pRegCloseKey.Call(hKey)

	valName, _ := syscall.UTF16PtrFromString(runValueName)
	if !enable {
		_, _, _ = pRegDeleteValueW.Call(hKey, uintptr(unsafe.Pointer(valName)))
		return nil
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	cmd := `"` + exe + `"`
	u, _ := syscall.UTF16FromString(cmd)
	r, _, _ = pRegSetValueExW.Call(hKey, uintptr(unsafe.Pointer(valName)), 0, regSZ, uintptr(unsafe.Pointer(&u[0])), uintptr(len(u)*2))
	if r != 0 {
		return fmt.Errorf("RegSetValueExW failed: %d", r)
	}
	return nil
}
