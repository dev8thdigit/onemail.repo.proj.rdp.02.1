package main

import (
	"errors"
	"fmt"
	"strings"
	"syscall"
	"time"
	"unsafe"
)

// Command ids shared by the notification-area menu and the Msfwr window.
// The window forwards its button clicks to the notification-area window as
// WM_COMMAND, so both surfaces run exactly the same actions.
const (
	initiateItem = 300
	stopItem     = 301
	disableItem  = 302
	exitItem     = 303
	copyItem     = 304
	createLink   = 305 // lParam: validity in hours
	openItem     = 306

	copyLinkButton  = 600 // copy the remote access URL and its access code
	clearLinkButton = 601 // clear the remote access URL
	hideButton      = 602 // window only: hide the window
	saveRAButton    = 603 // save the RA ID typed in the window
	validityList    = 604 // window only: how long a new URL stays valid

	tabStatus      = 700 // show the status panel
	tabLog         = 701 // show the live log panel
	tabDiagnostics = 702 // show the technical diagnostics panel
)

const panelClass = "MsfwrPanel"

// panelView is everything the Msfwr window shows. runUnattended builds it
// from its own state each time something changes and once a second while
// the window is open.
type panelView struct {
	state, headline, detail string
	code, pcName, relay     string
	active, count           string
	history                 []string
	ra, raText              string     // RA ID as RA-123456, and where it points
	link                    *savedLink // the remote access URL, nil when none
	linkText, linkNote      string
	linkBusy                bool // a create or clear is running

	// Tabs
	logLines []string
	capture  string
	diagGdiStill, diagDxStill, diagDxgiStill int
	diagBlackSuppressed, diagSwitches        int
	diagDxgiDisabled                         bool
	frameRate, uptime                        string

	// Diagnostics extras to debug connection failures.
	lastRelayError string
	lastTickState  string
	processStart   time.Time
}

// controlPanel is the Msfwr window: status, access code, controls, active
// connections and version. It runs on the notification-area thread, so it
// shares that message loop; closing it only hides it.
type controlPanel struct {
	window, tray uintptr
	render       func() panelView

	// Tab buttons across the top.
	tabStatusBtn, tabLogBtn, tabDiagnosticsBtn uintptr
	currentTab                                 int

	// Status tab controls.
	headline, detail, pc, relay, code      uintptr
	ra, raText                             uintptr
	active, count, history                 uintptr
	initiate, stop                         uintptr
	linkURL, linkPin, linkText, linkNote   uintptr
	validity, newLink, copyLink, clearLink uintptr
	statusControls                         []uintptr
	lastHistory                            []string
	raShown                                string

	// Log and Diagnostics tab controls.
	logPanel, diagPanel uintptr
	lastLogLines        []string
	lastDiagText        string
}

var (
	lbAddString     = uintptr(0x0180)
	lbResetContent  = uintptr(0x0184)
	lbSetHorizontal = uintptr(0x0194)
	cbAddString     = uintptr(0x0143)
	cbGetCurSel     = uintptr(0x0147)
	cbSetCurSel     = uintptr(0x014E)
)

// newControlPanel creates the window hidden. tray is the notification-area
// window that runs the commands.
func newControlPanel(instance, tray uintptr, render func() panelView) (*controlPanel, error) {
	p := &controlPanel{tray: tray, render: render, currentTab: tabStatus}
	panelError := errors.New("could not create the WINRSS.net window")
	dpi := uintptr(96)
	if proc := user.NewProc("GetDpiForSystem"); proc.Find() == nil {
		if value, _, _ := proc.Call(); value != 0 {
			dpi = value
		}
	}
	px := func(n uintptr) uintptr { return n * dpi / 96 }

	proc := syscall.NewCallback(func(window, msg, wParam, lParam uintptr) uintptr {
		switch msg {
		case 0x0010: // WM_CLOSE: hide; unattended access keeps running from the icon.
			showWindow.Call(window, 0)
			return 0
		case 0x0111: // WM_COMMAND
			if wParam>>16 != 0 { // notifications such as CBN_SELCHANGE
				return 0
			}
			switch id := wParam & 0xffff; id {
			case hideButton:
				showWindow.Call(window, 0)
			case tabStatus, tabLog, tabDiagnostics:
				p.showTab(int(id))
			case createLink:
				postMessage.Call(p.tray, 0x0111, id, uintptr(p.hours()))
			case initiateItem, stopItem, copyItem, copyLinkButton, clearLinkButton, saveRAButton, disableItem, exitItem:
				postMessage.Call(p.tray, 0x0111, id, 0)
			}
			return 0
		case 0x0113: // WM_TIMER: keep the session duration and link expiry current.
			if visible, _, _ := isWindowVisible.Call(window); visible != 0 {
				p.update()
			}
			return 0
		}
		result, _, _ := defaultWindow.Call(window, msg, wParam, lParam)
		return result
	})
	cursor, _, _ := user.NewProc("LoadCursorW").Call(0, 32512)
	class := indicatorClass{procedure: proc, instance: instance, cursor: cursor, icon: appIcon(instance), brush: 16, name: textPtr(panelClass)}
	if atom, _, _ := registerClass.Call(uintptr(unsafe.Pointer(&class))); atom == 0 {
		return nil, panelError
	}
	// WS_EX_TOOLWINDOW (0x80) with WS_CAPTION|WS_SYSMENU, fixed size: Msfwr
	// never shows a taskbar button. There is no minimize box because a tool
	// window would minimize to the desktop corner; Close and Hide hide it, and
	// the tray icon or the Start shortcut brings it back.
	window, _, _ := createWindow.Call(0x80, uintptr(unsafe.Pointer(class.name)), uintptr(unsafe.Pointer(textPtr("WINRSS.net"))),
		0x00ca0000, 0x80000000, 0x80000000, px(600), px(740), 0, 0, instance, 0)
	if window == 0 {
		return nil, panelError
	}
	p.window = window
	font, _, _ := getStockObject.Call(17)
	failed := false
	add := func(kind, text string, style, x, y, width, height, id uintptr) uintptr {
		child, _, _ := createWindow.Call(0, uintptr(unsafe.Pointer(textPtr(kind))), uintptr(unsafe.Pointer(textPtr(text))),
			0x50000000|style, px(x), px(y), px(width), px(height), window, id, instance, 0)
		if child == 0 {
			failed = true
		} else {
			sendWindow.Call(child, 0x0030, font, 1)
		}
		return child
	}
	const (
		group    = 0x7     // BS_GROUPBOX
		tab      = 0x10000 // WS_TABSTOP
		readOnly = 0x00800880
		listBox  = 0x00800000 | 0x00200000 | 0x00100000 | 0x100 | 0x1 | tab // WS_BORDER|WS_VSCROLL|WS_HSCROLL|LBS_NOINTEGRALHEIGHT|LBS_NOTIFY
	)
	const (
		comboList = 0x3 | 0x00200000 | tab // CBS_DROPDOWNLIST|WS_VSCROLL
		editField = 0x00800080 | tab       // WS_BORDER|ES_AUTOHSCROLL
	)
	const (
		// Multi-line read-only edit with vertical scrolling for the Log and Diagnostics tabs.
		multiLineReadOnly = 0x00800000 | // WS_BORDER
			0x00200000 | // WS_VSCROLL
			0x00000800 | // ES_READONLY
			0x00000004 | // ES_MULTILINE
			0x00000040 | // ES_AUTOVSCROLL
			0x00001000 // ES_WANTRETURN
	)

	// Tabs across the top.
	p.tabStatusBtn = add("BUTTON", "Status", tab, 12, 8, 80, 26, tabStatus)
	p.tabLogBtn = add("BUTTON", "Log", tab, 96, 8, 80, 26, tabLog)
	p.tabDiagnosticsBtn = add("BUTTON", "Diagnostics", tab, 180, 8, 100, 26, tabDiagnostics)

	// Status panel. All controls are collected in statusControls so the tab
	// switcher can hide them in one pass.
	addStatus := func(kind, text string, style, x, y, width, height, id uintptr) uintptr {
		c := add(kind, text, style, x, y+40, width, height, id)
		p.statusControls = append(p.statusControls, c)
		return c
	}
	addStatusGroup := func(text string, x, y, width, height uintptr) {
		p.statusControls = append(p.statusControls, add("BUTTON", text, group, x, y+40, width, height, 0))
	}

	addStatusGroup("Status", 12, 8, 560, 112)
	p.headline = addStatus("STATIC", "", 0, 26, 30, 532, 20, 0)
	p.detail = addStatus("STATIC", "", 0, 26, 52, 532, 36, 0)
	p.pc = addStatus("STATIC", "", 0, 26, 92, 200, 20, 0)
	p.relay = addStatus("STATIC", "", 0, 230, 92, 328, 20, 0)

	addStatusGroup("Access code and RA ID", 12, 126, 560, 92)
	p.code = addStatus("EDIT", "", readOnly, 26, 150, 170, 26, 0)
	p.statusControls = append(p.statusControls, add("BUTTON", "Copy access code", tab, 204, 188, 130, 30, copyItem))
	addStatus("STATIC", "RA ID:", 0, 346, 155, 40, 20, 0)
	p.ra = addStatus("EDIT", "", editField, 388, 150, 90, 26, 0)
	p.statusControls = append(p.statusControls, add("BUTTON", "Save", tab, 484, 188, 74, 30, saveRAButton))
	p.raText = addStatus("STATIC", "", 0, 26, 186, 532, 20, 0)

	addStatusGroup("Controls", 12, 224, 560, 62)
	p.initiate = addStatus("BUTTON", "Initiate: ask IT to connect", tab, 26, 246, 200, 30, initiateItem)
	p.stop = addStatus("BUTTON", "Stop current session", tab, 234, 246, 160, 30, stopItem)

	addStatusGroup("Remote access URL", 12, 292, 560, 134)
	p.linkURL = addStatus("EDIT", "", readOnly, 26, 316, 416, 26, 0)
	p.copyLink = addStatus("BUTTON", "Copy URL", tab, 450, 314, 108, 30, copyLinkButton)
	addStatus("STATIC", "Access code:", 0, 26, 353, 76, 20, 0)
	p.linkPin = addStatus("EDIT", "", readOnly, 104, 348, 90, 26, 0)
	addStatus("STATIC", "Valid for:", 0, 206, 353, 56, 20, 0)
	p.validity = addStatus("COMBOBOX", "", comboList, 264, 348, 100, 240, validityList)
	p.newLink = addStatus("BUTTON", "Create URL", tab, 372, 346, 120, 30, createLink)
	p.clearLink = addStatus("BUTTON", "Clear", tab, 498, 346, 60, 30, clearLinkButton)
	p.linkText = addStatus("STATIC", "", 0, 26, 382, 532, 18, 0)
	p.linkNote = addStatus("STATIC", "", 0, 26, 402, 532, 18, 0)

	addStatusGroup("Connections", 12, 432, 560, 170)
	p.active = addStatus("STATIC", "", 0, 26, 454, 532, 20, 0)
	p.count = addStatus("STATIC", "", 0, 26, 476, 532, 20, 0)
	addStatus("STATIC", "Recent sessions (since WINRSS.net started)", 0, 26, 500, 532, 18, 0)
	p.history = addStatus("LISTBOX", "", listBox, 26, 520, 532, 70, 0)

	p.statusControls = append(p.statusControls, add("STATIC", versionText(), 0, 14, 662, 230, 20, 0))
	p.statusControls = append(p.statusControls, add("BUTTON", "Turn off unattended…", tab, 250, 654, 150, 30, disableItem))
	p.statusControls = append(p.statusControls, add("BUTTON", "Hide", tab, 408, 654, 76, 30, hideButton))
	p.statusControls = append(p.statusControls, add("BUTTON", "Exit", tab, 492, 654, 80, 30, exitItem))

	// Log panel: a multi-line read-only edit that fills the body below the tabs.
	p.logPanel = add("EDIT", "", multiLineReadOnly, 12, 40, 560, 620, 0)

	// Diagnostics panel: a multi-line read-only edit that fills the body below the tabs.
	p.diagPanel = add("EDIT", "", multiLineReadOnly, 12, 40, 560, 620, 0)

	if failed {
		destroyWindow.Call(window)
		return nil, panelError
	}
	sendWindow.Call(p.history, lbSetHorizontal, px(900), 0)
	for _, hours := range linkHoursList {
		sendWindow.Call(p.validity, cbAddString, 0, uintptr(unsafe.Pointer(textPtr(formatValidity(hours)))))
	}
	for i, hours := range linkHoursList {
		if hours == defaultLinkHours {
			sendWindow.Call(p.validity, cbSetCurSel, uintptr(i), 0)
		}
	}
	p.showTab(tabStatus)
	if timer, _, _ := setWindowTimer.Call(window, 1, 1000, 0); timer == 0 {
		destroyWindow.Call(window)
		return nil, panelError
	}
	return p, nil
}

// show opens the window (or restores it) and brings it to the front.
func (p *controlPanel) show() {
	p.update()
	if minimized, _, _ := isIconic.Call(p.window); minimized != 0 {
		showWindow.Call(p.window, 9) // SW_RESTORE
	} else {
		showWindow.Call(p.window, 5) // SW_SHOW
	}
	setForeground.Call(p.window)
}

// visible reports whether the window is open, so dialogs can use it as owner.
func (p *controlPanel) visible() bool {
	if p == nil {
		return false
	}
	v, _, _ := isWindowVisible.Call(p.window)
	return v != 0
}

// showTab switches between Status, Log and Diagnostics. It updates the pressed
// look of the tab buttons and shows/hides the corresponding child controls.
func (p *controlPanel) showTab(tab int) {
	if p == nil {
		return
	}
	p.currentTab = tab
	for _, c := range p.statusControls {
		showWindow.Call(c, 0)
	}
	showWindow.Call(p.logPanel, 0)
	showWindow.Call(p.diagPanel, 0)
	switch tab {
	case tabStatus:
		for _, c := range p.statusControls {
			showWindow.Call(c, 5)
		}
	case tabLog:
		showWindow.Call(p.logPanel, 5)
	case tabDiagnostics:
		showWindow.Call(p.diagPanel, 5)
	}
	// Update button pressed state: a tab button is "pressed" when its tab is active.
	const bsPushed = 0x0004 // BS_PUSHLIKE gives a checkbox-like toggle look; we use BM_SETCHECK instead.
	for _, pair := range []struct {
		btn uintptr
		id  int
	}{
		{p.tabStatusBtn, tabStatus},
		{p.tabLogBtn, tabLog},
		{p.tabDiagnosticsBtn, tabDiagnostics},
	} {
		check := uintptr(0)
		if tab == pair.id {
			check = 1
		}
		// BM_SETCHECK = 0x00F1
		sendWindow.Call(pair.btn, 0x00F1, check, 0)
	}
	p.update()
}

func (p *controlPanel) update() {
	if p == nil {
		return
	}
	v := p.render()
	if p.currentTab == tabStatus {
		setText(p.headline, v.headline)
		setText(p.detail, v.detail)
		setText(p.pc, "This PC: "+v.pcName)
		setText(p.relay, "Relay: "+v.relay)
		if editText(p.code) != v.code {
			setText(p.code, v.code)
		}
		// Fill the RA ID box when it changes, but never while the user types.
		if v.ra != p.raShown {
			setText(p.ra, v.ra)
			p.raShown = v.ra
		}
		setText(p.raText, v.raText)
		setText(p.active, v.active)
		setText(p.count, v.count)
		enable(p.initiate, v.state == "ready" || v.state == "calling")
		if v.state == "calling" {
			setText(p.initiate, "Initiate again: resend request")
		} else {
			setText(p.initiate, "Initiate: ask IT to connect")
		}
		enable(p.stop, v.state == "connected")
		if !sameLines(v.history, p.lastHistory) {
			fillList(p.history, v.history, "No sessions yet.")
			p.lastHistory = v.history
		}
		url, pin := "", ""
		if v.link != nil {
			url, pin = v.link.shareURL(), v.link.Pin
			setText(p.newLink, "Create new URL")
		} else {
			setText(p.newLink, "Create URL")
		}
		if editText(p.linkURL) != url {
			setText(p.linkURL, url)
		}
		if editText(p.linkPin) != pin {
			setText(p.linkPin, pin)
		}
		setText(p.linkText, v.linkText)
		setText(p.linkNote, v.linkNote)
		enable(p.newLink, !v.linkBusy && v.state != "connected")
		enable(p.validity, !v.linkBusy)
		enable(p.copyLink, !v.linkBusy && v.link != nil)
		enable(p.clearLink, !v.linkBusy && v.link != nil)
	}
	if p.currentTab == tabLog {
		if !sameLines(v.logLines, p.lastLogLines) {
			text := "No log entries yet."
			if len(v.logLines) > 0 {
				text = strings.Join(v.logLines, "\r\n")
			}
			setText(p.logPanel, text)
			// Scroll to the bottom: EM_LINESCROLL wParam=0, lParam=large number.
			sendWindow.Call(p.logPanel, 0x00B6, 0, 0x7FFFFFFF)
			p.lastLogLines = v.logLines
		}
	}
	if p.currentTab == tabDiagnostics {
		diag := p.formatDiagnostics(v)
		if diag != p.lastDiagText {
			setText(p.diagPanel, diag)
			p.lastDiagText = diag
		}
	}
}

// formatDiagnostics builds the text for the Diagnostics tab from the current
// panel view. It intentionally uses plain labels so support staff can read it.
func (p *controlPanel) formatDiagnostics(v panelView) string {
	capture := v.capture
	if capture == "" {
		capture = "not streaming"
	}
	var b strings.Builder
	b.WriteString("Screen capture\r\n")
	b.WriteString(fmt.Sprintf("  Path:        %s\r\n", capture))
	b.WriteString(fmt.Sprintf("  DXGI disabled: %v\r\n", v.diagDxgiDisabled))
	b.WriteString(fmt.Sprintf("  GDI still:   %d frames\r\n", v.diagGdiStill))
	b.WriteString(fmt.Sprintf("  D3D9 still:  %d frames\r\n", v.diagDxStill))
	b.WriteString(fmt.Sprintf("  DXGI still:  %d frames\r\n", v.diagDxgiStill))
	b.WriteString(fmt.Sprintf("  Black suppressed: %d frames\r\n", v.diagBlackSuppressed))
	b.WriteString(fmt.Sprintf("  Path switches:    %d\r\n", v.diagSwitches))
	b.WriteString("\r\n")
	b.WriteString("Session\r\n")
	b.WriteString(fmt.Sprintf("  State:       %s\r\n", v.state))
	b.WriteString(fmt.Sprintf("  Last tick:   %s\r\n", v.lastTickState))
	b.WriteString(fmt.Sprintf("  Frame rate:  %s\r\n", v.frameRate))
	b.WriteString(fmt.Sprintf("  Uptime:      %s\r\n", v.uptime))
	if v.lastRelayError != "" {
		b.WriteString(fmt.Sprintf("  Last error:  %s\r\n", v.lastRelayError))
	}
	b.WriteString("\r\n")
	b.WriteString("Process\r\n")
	if !v.processStart.IsZero() {
		b.WriteString(fmt.Sprintf("  Started:     %s ago\r\n", formatDuration(time.Since(v.processStart))))
	}
	b.WriteString(fmt.Sprintf("  Version:     %s\r\n", versionText()))
	b.WriteString("\r\n")
	b.WriteString("Log file\r\n")
	if path := logPath(); path != "" {
		b.WriteString(fmt.Sprintf("  %s\r\n", path))
	} else {
		b.WriteString("  (not opened yet)\r\n")
	}
	return b.String()
}

// hours is the validity chosen in the list, 24 hours unless changed.
func (p *controlPanel) hours() int {
	i, _, _ := sendWindow.Call(p.validity, cbGetCurSel, 0, 0)
	if int32(i) < 0 || int(i) >= len(linkHoursList) {
		return defaultLinkHours
	}
	return linkHoursList[i]
}

func fillList(list uintptr, lines []string, empty string) {
	sendWindow.Call(list, lbResetContent, 0, 0)
	if len(lines) == 0 {
		sendWindow.Call(list, lbAddString, 0, uintptr(unsafe.Pointer(textPtr(empty))))
		return
	}
	for _, line := range lines {
		sendWindow.Call(list, lbAddString, 0, uintptr(unsafe.Pointer(textPtr(line))))
	}
}

// appIcon is the WINRSS.net logo embedded in the program (icon resource 1,
// from winres/app.ico), or the standard application icon if it is missing.
func appIcon(instance uintptr) uintptr {
	loadIcon := user.NewProc("LoadIconW")
	if icon, _, _ := loadIcon.Call(instance, 1); icon != 0 {
		return icon
	}
	icon, _, _ := loadIcon.Call(0, 32512) // IDI_APPLICATION
	return icon
}
