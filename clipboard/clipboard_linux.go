// SPDX-License-Identifier: Apache-2.0
// Copyright (C) 2026 Fabrintek Engenharia Digital Ltda

//go:build linux

package clipboard

import (
	"bytes"
	"context"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/barahn/remotekit/internal/x11"
	"github.com/jezek/xgb"
	"github.com/jezek/xgb/xproto"
)

// LinuxClipboard implements system clipboard reading and writing on Linux (Native X11, Wayland, CLI tools).
type LinuxClipboard struct {
	mu             sync.RWMutex
	memoryFallback string
	filesFallback  FileList
	x11Driver      *x11Driver
}

type x11Driver struct {
	mu             sync.RWMutex
	conn           *xgb.Conn
	win            xproto.Window
	clipAtom       xproto.Atom
	primaryAtom    xproto.Atom
	utf8Atom       xproto.Atom
	stringAtom     xproto.Atom
	textAtom       xproto.Atom
	plainAtom      xproto.Atom
	plainUtf8Atom  xproto.Atom
	targetsAtom    xproto.Atom
	propAtom       xproto.Atom
	uriListAtom    xproto.Atom
	gnomeFilesAtom xproto.Atom
	text           string
	files          FileList
	stopChan       chan struct{}

	// Dedicated reader connection and window for ConvertSelection requests.
	// Using a separate connection avoids racing with the event loop that handles
	// SelectionRequest events on the primary conn.
	readerMu   sync.Mutex
	readerConn *xgb.Conn
	readerWin  xproto.Window
}

func internAtom(conn *xgb.Conn, name string) xproto.Atom {
	if len(name) > 65535 {
		return 0
	}
	reply, err := xproto.InternAtom(conn, false, uint16(len(name)), name).Reply() // #nosec G115 -- length checked
	if err != nil {
		return 0
	}
	return reply.Atom
}

func initX11Driver() *x11Driver {
	conn, err := x11.NewConn()
	if err != nil {
		return nil
	}

	setup := xproto.Setup(conn)
	screen := setup.DefaultScreen(conn)

	win, err := xproto.NewWindowId(conn)
	if err != nil {
		conn.Close()
		return nil
	}

	err = xproto.CreateWindowChecked(conn, screen.RootDepth, win, screen.Root, 0, 0, 1, 1, 0,
		xproto.WindowClassInputOutput, screen.RootVisual, 0, []uint32{}).Check()
	if err != nil {
		conn.Close()
		return nil
	}

	// Create a dedicated secondary connection for reading clipboard from external owners.
	// This prevents the ConvertSelection exchange from interfering with the primary
	// event loop that must remain responsive to SelectionRequest events.
	readerConn, err := x11.NewConn()
	if err != nil {
		// Non-fatal: fall back to CLI tools for GetText.
		readerConn = nil
	}

	var readerWin xproto.Window
	if readerConn != nil {
		rSetup := xproto.Setup(readerConn)
		rScreen := rSetup.DefaultScreen(readerConn)
		readerWin, err = xproto.NewWindowId(readerConn)
		if err != nil || xproto.CreateWindowChecked(readerConn, rScreen.RootDepth, readerWin, rScreen.Root, 0, 0, 1, 1, 0,
			xproto.WindowClassInputOutput, rScreen.RootVisual, 0, []uint32{}).Check() != nil {
			readerConn.Close()
			readerConn = nil
		}
	}

	d := &x11Driver{
		conn:           conn,
		win:            win,
		clipAtom:       internAtom(conn, "CLIPBOARD"),
		primaryAtom:    internAtom(conn, "PRIMARY"),
		utf8Atom:       internAtom(conn, "UTF8_STRING"),
		stringAtom:     internAtom(conn, "STRING"),
		textAtom:       internAtom(conn, "TEXT"),
		plainAtom:      internAtom(conn, "text/plain"),
		plainUtf8Atom:  internAtom(conn, "text/plain;charset=utf-8"),
		targetsAtom:    internAtom(conn, "TARGETS"),
		propAtom:       internAtom(conn, "BARAHN_CLIPBOARD_PROP"),
		uriListAtom:    internAtom(conn, "text/uri-list"),
		gnomeFilesAtom: internAtom(conn, "x-special/gnome-copied-files"),
		stopChan:       make(chan struct{}),
		readerConn:     readerConn,
		readerWin:      readerWin,
	}

	go d.eventLoop()
	return d
}

func (d *x11Driver) eventLoop() {
	for {
		select {
		case <-d.stopChan:
			return
		default:
			ev, err := d.conn.WaitForEvent()
			if err != nil {
				return
			}
			if req, ok := ev.(xproto.SelectionRequestEvent); ok {
				d.handleSelectionRequest(req)
			}
		}
	}
}

func (d *x11Driver) handleSelectionRequest(req xproto.SelectionRequestEvent) {
	d.mu.RLock()
	currentText := d.text
	currentFiles := d.files
	d.mu.RUnlock()

	respProperty := req.Property
	if respProperty == 0 {
		respProperty = req.Target
	}

	switch req.Target {
	case d.targetsAtom:
		targets := []uint32{
			uint32(d.targetsAtom),
			uint32(d.utf8Atom),
			uint32(d.plainUtf8Atom),
			uint32(d.plainAtom),
			uint32(d.stringAtom),
			uint32(d.textAtom),
		}
		if len(currentFiles.Files) > 0 {
			targets = append(targets, uint32(d.gnomeFilesAtom), uint32(d.uriListAtom))
		}
		raw := make([]byte, len(targets)*4)
		for i, t := range targets {
			raw[i*4] = byte(t)
			raw[i*4+1] = byte(t >> 8)
			raw[i*4+2] = byte(t >> 16)
			raw[i*4+3] = byte(t >> 24)
		}
		_ = xproto.ChangePropertyChecked(d.conn, xproto.PropModeReplace, req.Requestor, respProperty, xproto.AtomAtom, 32, uint32(len(targets)), raw).Check() // #nosec G115
	case d.utf8Atom, d.stringAtom, d.textAtom, d.plainUtf8Atom, d.plainAtom:
		data := []byte(currentText)
		_ = xproto.ChangePropertyChecked(d.conn, xproto.PropModeReplace, req.Requestor, respProperty, req.Target, 8, uint32(len(data)), data).Check() // #nosec G115
	case d.uriListAtom:
		data := []byte(EncodeURIList(currentFiles.Files))
		_ = xproto.ChangePropertyChecked(d.conn, xproto.PropModeReplace, req.Requestor, respProperty, req.Target, 8, uint32(len(data)), data).Check() // #nosec G115
	case d.gnomeFilesAtom:
		data := []byte(EncodeGnomeCopiedFiles(currentFiles))
		_ = xproto.ChangePropertyChecked(d.conn, xproto.PropModeReplace, req.Requestor, respProperty, req.Target, 8, uint32(len(data)), data).Check() // #nosec G115
	default:
		respProperty = 0
	}

	notify := xproto.SelectionNotifyEvent{
		Time:      req.Time,
		Requestor: req.Requestor,
		Selection: req.Selection,
		Target:    req.Target,
		Property:  respProperty,
	}

	_ = xproto.SendEventChecked(d.conn, false, req.Requestor, 0, string(notify.Bytes())).Check()
}

func (d *x11Driver) SetText(text string) error {
	d.mu.Lock()
	d.text = text
	d.mu.Unlock()

	now := xproto.Timestamp(xproto.TimeCurrentTime)
	_ = xproto.SetSelectionOwnerChecked(d.conn, d.win, d.clipAtom, now).Check()
	_ = xproto.SetSelectionOwnerChecked(d.conn, d.win, d.primaryAtom, now).Check()
	return nil
}

func (d *x11Driver) convertAndReadProperty(clipAtom, targetAtom, propAtom xproto.Atom) (string, error) {
	xproto.ConvertSelection(d.readerConn, d.readerWin, clipAtom, targetAtom, propAtom, xproto.TimeCurrentTime)

	timeout := time.After(200 * time.Millisecond)
	for {
		select {
		case <-timeout:
			return "", nil
		default:
			ev, err := d.readerConn.PollForEvent()
			if err != nil {
				return "", err
			}
			if ev == nil {
				time.Sleep(5 * time.Millisecond)
				continue
			}
			if selNotify, ok := ev.(xproto.SelectionNotifyEvent); ok {
				if selNotify.Property == 0 {
					return "", nil
				}
				prop, err := xproto.GetProperty(d.readerConn, true, d.readerWin, selNotify.Property, xproto.GetPropertyTypeAny, 0, 1024*1024).Reply()
				if err != nil {
					return "", err
				}
				return string(prop.Value), nil
			}
		}
	}
}

// clipboardOwner says who owns the CLIPBOARD selection, as far as the X server
// will tell.
type clipboardOwner int

const (
	ownerOther clipboardOwner = iota // another client, or unknown
	ownerSelf
	ownerNobody
)

func (d *x11Driver) clipboardOwner() clipboardOwner {
	if d.conn == nil {
		return ownerOther
	}
	reply, err := xproto.GetSelectionOwner(d.conn, d.clipAtom).Reply()
	if err != nil {
		return ownerOther
	}
	switch reply.Owner {
	case d.win:
		return ownerSelf
	case 0:
		return ownerNobody
	}
	return ownerOther
}

func (d *x11Driver) cachedText() string {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.text
}

func (d *x11Driver) cachedFiles() FileList {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.files
}

// requestSelection asks the selection's owner for it as target, on the
// reader connection. Callers hold readerMu and have checked readerConn.
func (d *x11Driver) requestSelection(target string) (string, error) {
	propAtom := internAtom(d.readerConn, "BARAHN_TEMP_READ_PROP")
	clipAtom := internAtom(d.readerConn, "CLIPBOARD")
	return d.convertAndReadProperty(clipAtom, internAtom(d.readerConn, target), propAtom)
}

// GetText retrieves the current clipboard text.
func (d *x11Driver) GetText() (string, error) {
	// 1. Fast path: check if we are the current clipboard owner.
	switch d.clipboardOwner() {
	case ownerSelf:
		return d.cachedText(), nil
	case ownerNobody:
		return "", nil
	}

	// 2. Slow path: request the selection from external owner
	d.readerMu.Lock()
	defer d.readerMu.Unlock()

	if d.readerConn == nil {
		return d.cachedText(), nil
	}
	if res, err := d.requestSelection("UTF8_STRING"); err == nil && res != "" {
		return res, nil
	}
	return d.cachedText(), nil
}

// SetFiles sets the file list on X11 clipboard.
func (d *x11Driver) SetFiles(list FileList) error {
	d.mu.Lock()
	d.files = list
	d.mu.Unlock()

	now := xproto.Timestamp(xproto.TimeCurrentTime)
	_ = xproto.SetSelectionOwnerChecked(d.conn, d.win, d.clipAtom, now).Check()
	_ = xproto.SetSelectionOwnerChecked(d.conn, d.win, d.primaryAtom, now).Check()
	return nil
}

// GetFiles retrieves file list from X11 clipboard.
func (d *x11Driver) GetFiles() (FileList, error) {
	switch d.clipboardOwner() {
	case ownerSelf:
		return d.cachedFiles(), nil
	case ownerNobody:
		return FileList{}, nil
	}

	d.readerMu.Lock()
	defer d.readerMu.Unlock()

	if d.readerConn == nil {
		return d.cachedFiles(), nil
	}
	if fl, ok := d.readGnomeFiles(); ok {
		return fl, nil
	}
	if fl, ok := d.readURIList(); ok {
		return fl, nil
	}
	return d.cachedFiles(), nil
}

// readGnomeFiles reads the selection as GNOME's copied-files format. Callers
// hold readerMu.
func (d *x11Driver) readGnomeFiles() (FileList, bool) {
	res, err := d.requestSelection("x-special/gnome-copied-files")
	if err != nil || len(res) == 0 {
		return FileList{}, false
	}
	fl, parseErr := DecodeGnomeCopiedFiles(res)
	return fl, parseErr == nil && len(fl.Files) > 0
}

// readURIList reads the selection as a text/uri-list. Callers hold readerMu.
func (d *x11Driver) readURIList() (FileList, bool) {
	res, err := d.requestSelection("text/uri-list")
	if err != nil || len(res) == 0 {
		return FileList{}, false
	}
	files := DecodeURIList(res)
	return FileList{Files: files, Cut: false}, len(files) > 0
}

func NewManager() Manager {
	driver := initX11Driver()
	return &LinuxClipboard{
		x11Driver: driver,
	}
}

// clipboardTool is a command-line clipboard program: the arguments that make
// it print the clipboard, and the ones that make it read it from stdin.
type clipboardTool struct {
	name      string
	readArgs  []string
	writeArgs []string
}

// Tried in order after the native X11 driver: Wayland, then the X11 CLIs.
var clipboardTools = []clipboardTool{
	{"wl-paste", []string{"--no-newline"}, nil},
	{"xclip", []string{"-selection", "clipboard", "-o"}, []string{"-selection", "clipboard"}},
	{"xsel", []string{"--clipboard", "--output"}, []string{"--clipboard", "--input"}},
}

// clipboardWriters is the same order as clipboardTools, with wl-copy writing
// where wl-paste reads.
var clipboardWriters = []clipboardTool{
	{"wl-copy", nil, nil},
	clipboardTools[1],
	clipboardTools[2],
}

// readClipboardTool runs the tool and returns what it printed, if it is
// installed and printed anything.
func readClipboardTool(ctx context.Context, t clipboardTool) (string, bool) {
	path, err := exec.LookPath(t.name)
	if err != nil {
		return "", false
	}
	cmd := exec.CommandContext(ctx, path, t.readArgs...) // #nosec G204 -- path resolved via exec.LookPath
	var out bytes.Buffer
	cmd.Stdout = &out
	if err := cmd.Run(); err != nil || out.Len() == 0 {
		return "", false
	}
	return out.String(), true
}

// writeClipboardTool feeds text to the tool, reporting whether it ran.
func writeClipboardTool(ctx context.Context, t clipboardTool, text string) bool {
	path, err := exec.LookPath(t.name)
	if err != nil {
		return false
	}
	cmd := exec.CommandContext(ctx, path, t.writeArgs...) // #nosec G204 -- path resolved via exec.LookPath
	cmd.Stdin = strings.NewReader(text)
	return cmd.Run() == nil
}

func (lc *LinuxClipboard) GetText(ctx context.Context) (string, error) {
	// 1. Try Native Pure Go X11 Driver (reutilizes persistent connections)
	if lc.x11Driver != nil {
		if text, err := lc.x11Driver.GetText(); err == nil && text != "" {
			return text, nil
		}
	}

	// 2. Try wl-paste (Wayland), then xclip and xsel (X11 CLI fallbacks)
	for _, t := range clipboardTools {
		if text, ok := readClipboardTool(ctx, t); ok {
			return text, nil
		}
	}

	// 3. Memory fallback
	lc.mu.RLock()
	defer lc.mu.RUnlock()
	return lc.memoryFallback, nil
}

func (lc *LinuxClipboard) SetText(ctx context.Context, text string) error {
	lc.mu.Lock()
	lc.memoryFallback = text
	lc.mu.Unlock()

	// 1. Try Native Pure Go X11 Driver
	if lc.x11Driver != nil {
		if err := lc.x11Driver.SetText(text); err == nil {
			return nil
		}
	}

	// 2. Try wl-copy (Wayland), then xclip and xsel (X11 CLI fallbacks)
	for _, t := range clipboardWriters {
		if writeClipboardTool(ctx, t, text) {
			return nil
		}
	}
	return nil
}

// GetFiles retrieves the file list from the Linux clipboard.
func (lc *LinuxClipboard) GetFiles(ctx context.Context) (FileList, error) {
	if lc.x11Driver != nil {
		if fl, err := lc.x11Driver.GetFiles(); err == nil && len(fl.Files) > 0 {
			return fl, nil
		}
	}
	lc.mu.RLock()
	defer lc.mu.RUnlock()
	return lc.filesFallback, nil
}

// SetFiles sets the file list on the Linux clipboard.
func (lc *LinuxClipboard) SetFiles(ctx context.Context, list FileList) error {
	lc.mu.Lock()
	lc.filesFallback = list
	lc.mu.Unlock()

	if lc.x11Driver != nil {
		if err := lc.x11Driver.SetFiles(list); err == nil {
			return nil
		}
	}
	return nil
}
