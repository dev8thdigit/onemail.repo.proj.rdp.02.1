package main

import (
	"errors"
	"image"
	"testing"
)

// fakeSource lets tests drive the two capture paths without Windows APIs.
// A non-nil frame with nil rects simulates "nothing changed but last frame is
// still visible", which is what the real capturer returns on quiet frames.
type fakeSource struct {
	gdiFrames  []*image.RGBA
	dxgiFrames []*image.RGBA
	dxFrames   []*image.RGBA
	gdiIdx     int
	dxgiIdx    int
	dxIdx      int
	gdiErr     error
	dxgiErr    error
	dxErr      error
	last       *image.RGBA
}

func (f *fakeSource) next(frames []*image.RGBA, idx int) (*image.RGBA, int, int, []image.Rectangle, int, error) {
	if idx >= len(frames) {
		if f.last == nil {
			return nil, 0, 0, nil, idx, nil
		}
		return f.last, f.last.Rect.Dx(), f.last.Rect.Dy(), nil, idx, nil
	}
	img := frames[idx]
	idx++
	if img == nil {
		// Stale echo: keep showing the last known frame.
		if f.last == nil {
			return nil, 0, 0, nil, idx, nil
		}
		return f.last, f.last.Rect.Dx(), f.last.Rect.Dy(), nil, idx, nil
	}
	f.last = img
	return img, img.Rect.Dx(), img.Rect.Dy(), []image.Rectangle{img.Rect}, idx, nil
}

func (f *fakeSource) grab() (*image.RGBA, int, int, []image.Rectangle, error) {
	if f.gdiErr != nil {
		return nil, 0, 0, nil, f.gdiErr
	}
	img, w, h, rects, idx, err := f.next(f.gdiFrames, f.gdiIdx)
	f.gdiIdx = idx
	return img, w, h, rects, err
}

func (f *fakeSource) grabDXGI() (*image.RGBA, int, int, []image.Rectangle, error) {
	if f.dxgiErr != nil {
		return nil, 0, 0, nil, f.dxgiErr
	}
	img, w, h, rects, idx, err := f.next(f.dxgiFrames, f.dxgiIdx)
	f.dxgiIdx = idx
	return img, w, h, rects, err
}

func (f *fakeSource) grabDX() (*image.RGBA, int, int, []image.Rectangle, error) {
	if f.dxErr != nil {
		return nil, 0, 0, nil, f.dxErr
	}
	img, w, h, rects, idx, err := f.next(f.dxFrames, f.dxIdx)
	f.dxIdx = idx
	return img, w, h, rects, err
}

func newFrame(w, h int, v byte) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for i := 0; i < len(img.Pix); i += 4 {
		img.Pix[i], img.Pix[i+1], img.Pix[i+2], img.Pix[i+3] = v, v, v, 255
	}
	return img
}

func isBlack(img *image.RGBA) bool {
	for i := 0; i < len(img.Pix); i += 4 {
		if img.Pix[i] != 0 || img.Pix[i+1] != 0 || img.Pix[i+2] != 0 {
			return false
		}
	}
	return true
}

func TestGrabTrackedSwitchesToD3D9AfterQuietFrames(t *testing.T) {
	oldGdiStill, oldDxStill, oldCapturePath, oldLastGood := gdiStill, dxStill, capturePath, lastGoodFrame
	gdiStill, dxStill, capturePath, lastGoodFrame = 0, 0, "gdi", nil
	defer func() { gdiStill, dxStill, capturePath, lastGoodFrame = oldGdiStill, oldDxStill, oldCapturePath, oldLastGood }()

	// First GDI frame establishes the image; the next gdiQuietFrames entries
	// are nil so the fake reports "nothing changed" while still returning the
	// last frame. That many quiet ticks flips the path to DXGI; because DXGI is
	// unavailable in this test it immediately falls back to D3D9.
	gdi := make([]*image.RGBA, 1+gdiQuietFrames)
	gdi[0] = newFrame(10, 10, 1)
	dx := []*image.RGBA{newFrame(10, 10, 99)}
	src := &fakeSource{gdiFrames: gdi, dxgiErr: errors.New("no dxgi"), dxFrames: dx}

	for i := 0; i < 1+gdiQuietFrames; i++ {
		img, _, _, rects, err := grabTracked(src)
		if err != nil {
			t.Fatalf("frame %d: %v", i, err)
		}
		// The very first grab has no previous frame, so it reports a full update.
		if i > 0 && rects != nil {
			t.Fatalf("frame %d: fake GDI should report no change", i)
		}
		if img == nil || isBlack(img) {
			t.Fatalf("frame %d: GDI path returned a black/nil frame", i)
		}
		// The path flips away from gdi only at the end of the last quiet frame.
		if i < gdiQuietFrames && captureMethod() != "gdi" {
			t.Fatalf("frame %d: expected gdi, got %s", i, captureMethod())
		}
	}

	// After the quiet threshold the next tick tries DXGI; because DXGI is
	// unavailable it falls back to D3D9.
	img, _, _, rects, err := grabTracked(src)
	if err != nil {
		t.Fatalf("fallback dx grab: %v", err)
	}
	if captureMethod() != "d3d9" {
		t.Fatalf("expected d3d9 after quiet threshold, got %s", captureMethod())
	}
	if img == nil || isBlack(img) {
		t.Fatal("fallback dx grab returned a black/nil frame")
	}

	img, _, _, rects, err = grabTracked(src)
	if err != nil {
		t.Fatalf("dx grab: %v", err)
	}
	if rects == nil {
		t.Fatal("dx grab should report a changed frame")
	}
	if captureMethod() != "d3d9" {
		t.Fatalf("expected d3d9 after switch, got %s", captureMethod())
	}
	if img == nil || isBlack(img) {
		t.Fatal("dx grab returned a black/nil frame")
	}
}

func TestGrabTrackedFallsBackWhenD3D9EchoesStaleFrames(t *testing.T) {
	oldGdiStill, oldCapturePath, oldDxStill, oldLastGood := gdiStill, capturePath, dxStill, lastGoodFrame
	gdiStill, capturePath, dxStill, lastGoodFrame = 0, "d3d9", 0, nil
	defer func() { gdiStill, capturePath, dxStill, lastGoodFrame = oldGdiStill, oldCapturePath, oldDxStill, oldLastGood }()

	first := newFrame(10, 10, 55)
	// nil DX frames mean the compositor echoed the previous frame.
	src := &fakeSource{dxFrames: []*image.RGBA{first, nil, nil}}

	img, _, _, rects, err := grabTracked(src)
	if err != nil {
		t.Fatalf("first dx grab: %v", err)
	}
	if rects == nil || isBlack(img) {
		t.Fatalf("first dx grab should be changed and non-black, got rects=%v black=%v", rects, isBlack(img))
	}

	// Stale echoes keep returning the last known image, never a black frame.
	for i := 0; i < 2; i++ {
		img, _, _, rects, err = grabTracked(src)
		if err != nil {
			t.Fatalf("stale echo %d: %v", i, err)
		}
		if rects != nil {
			t.Fatalf("stale echo %d should report no change", i)
		}
		if img == nil || isBlack(img) {
			t.Fatalf("stale echo %d produced a black/nil frame", i)
		}
	}
}

func TestGrabTrackedSuppressesBlackD3D9Frame(t *testing.T) {
	oldGdiStill, oldCapturePath, oldDxStill, oldLastGood := gdiStill, capturePath, dxStill, lastGoodFrame
	gdiStill, capturePath, dxStill, lastGoodFrame = 0, "d3d9", 0, nil
	defer func() { gdiStill, capturePath, dxStill, lastGoodFrame = oldGdiStill, oldCapturePath, oldDxStill, oldLastGood }()

	first := newFrame(10, 10, 55)
	black := image.NewRGBA(image.Rect(0, 0, 10, 10))
	src := &fakeSource{dxFrames: []*image.RGBA{first, black}}

	img, _, _, rects, err := grabTracked(src)
	if err != nil {
		t.Fatalf("first dx grab: %v", err)
	}
	if rects == nil || isBlack(img) {
		t.Fatalf("first dx grab should be changed and non-black, got rects=%v black=%v", rects, isBlack(img))
	}

	// A black D3D9 frame that differs from the previous one must not be
	// emitted; the previous non-black frame stays visible.
	img, _, _, rects, err = grabTracked(src)
	if err != nil {
		t.Fatalf("black dx grab: %v", err)
	}
	if rects != nil {
		t.Fatal("black frame should have been suppressed")
	}
	if img == nil || isBlack(img) {
		t.Fatal("suppressed black frame should keep the previous image")
	}
}

func TestGrabTrackedSwitchesBackToGDIWhenItRecovers(t *testing.T) {
	oldGdiStill, oldCapturePath, oldDxStill, oldLastGood := gdiStill, capturePath, dxStill, lastGoodFrame
	gdiStill, capturePath, dxStill, lastGoodFrame = 0, "d3d9", 0, nil
	defer func() { gdiStill, capturePath, dxStill, lastGoodFrame = oldGdiStill, oldCapturePath, oldDxStill, oldLastGood }()

	first := newFrame(10, 10, 55)
	gdiLive := newFrame(10, 10, 77)
	// D3D9 goes quiet, then GDI starts producing content again.
	src := &fakeSource{dxFrames: []*image.RGBA{first, nil, nil}, gdiFrames: []*image.RGBA{nil, gdiLive}}

	img, _, _, rects, err := grabTracked(src)
	if err != nil {
		t.Fatalf("first dx grab: %v", err)
	}
	if rects == nil || isBlack(img) {
		t.Fatalf("first dx grab should be changed and non-black, got rects=%v black=%v", rects, isBlack(img))
	}

	for i := 0; i < dxProbeGdiAfter; i++ {
		img, _, _, rects, err = grabTracked(src)
		if err != nil {
			t.Fatalf("quiet dx frame %d: %v", i, err)
		}
		if rects != nil {
			t.Fatalf("quiet dx frame %d should report no change", i)
		}
		if captureMethod() != "d3d9" {
			t.Fatalf("quiet frame %d should still use d3d9", i)
		}
	}

	img, _, _, rects, err = grabTracked(src)
	if err != nil {
		t.Fatalf("gdi recovery grab: %v", err)
	}
	if rects == nil {
		t.Fatal("gdi recovery should report a changed frame")
	}
	if captureMethod() != "gdi" {
		t.Fatalf("expected gdi after recovery, got %s", captureMethod())
	}
	if img == nil || isBlack(img) {
		t.Fatal("gdi recovery returned a black/nil frame")
	}
}
