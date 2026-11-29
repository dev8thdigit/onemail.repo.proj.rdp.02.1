package main

import (
	"bytes"
	"errors"
	"syscall"
	"unsafe"
)

var (
	d3d11       = syscall.NewLazyDLL("d3d11.dll")
	dxgi        = syscall.NewLazyDLL("dxgi.dll")
	d3d11Create = d3d11.NewProc("D3D11CreateDevice")
)

// D3D11/DXGI constants used by the Desktop Duplication capture path.
const (
	d3d11SdkVersion            = 7
	d3d11CreateDeviceBgra      = 0x00000020 // D3D11_CREATE_DEVICE_BGRA_SUPPORT
	d3d11UsageStaging          = 3
	d3d11CpuAccessRead         = 0x20000
	dxgiFormatB8G8R8A8Unorm    = 87
	dxgiErrorAccessLost        = 0x887A0026
	dxgiErrorWaitTimeout       = 0x887A0027
	dxgiErrorSessionDisconnected = 0x887A0028
)

// Vtable indices for the COM interfaces used by Desktop Duplication.
const (
	// IUnknown
	iQueryInterface = 0
	iRelease        = 2

	// ID3D11Device
	iD3D11CreateTexture2D     = 5
	iD3D11GetImmediateContext = 40

	// ID3D11DeviceContext
	iD3D11Map          = 14
	iD3D11Unmap        = 15
	iD3D11CopyResource = 47

	// ID3D11Texture2D
	iD3D11Texture2DGetDesc = 10

	// IDXGIDevice
	iDXGIDeviceGetAdapter = 7

	// IDXGIAdapter
	iDXGIAdapterEnumOutputs = 7

	// IDXGIOutput
	iDXGIOutputGetDesc = 7

	// IDXGIOutput1
	iDXGIOutput1DuplicateOutput = 22

	// IDXGIOutputDuplication
	iDXGIOutputDuplicationGetDesc        = 8
	iDXGIOutputDuplicationAcquireNextFrame = 9
	iDXGIOutputDuplicationReleaseFrame   = 15
)

// guid is the binary layout of a Windows GUID.
type guid struct {
	Data1 uint32
	Data2 uint16
	Data3 uint16
	Data4 [8]byte
}

var (
	iidIDXGIDevice     = guid{0x54ec77fa, 0x1377, 0x44e6, [8]byte{0x8c, 0x23, 0x3d, 0x11, 0xf4, 0xb7, 0xc5, 0x03}}
	iidIDXGIOutput1    = guid{0x00cddea8, 0x939b, 0x4b83, [8]byte{0xa3, 0x40, 0xa6, 0x85, 0x22, 0x66, 0x66, 0xcc}}
	iidIDXGIResource   = guid{0x919a2856, 0x4f0a, 0x4d0a, [8]byte{0xb5, 0x6e, 0x33, 0x24, 0x4f, 0x4f, 0x11, 0x98}}
	iidID3D11Texture2D = guid{0x6f15aaf2, 0xd208, 0x4e89, [8]byte{0x9a, 0xb4, 0x48, 0x95, 0x35, 0xd3, 0x4f, 0x9c}}
)

// d3d11SampleDesc mirrors DXGI_SAMPLE_DESC.
type d3d11SampleDesc struct {
	Count   uint32
	Quality uint32
}

// d3d11Texture2DDesc mirrors D3D11_TEXTURE2D_DESC.
type d3d11Texture2DDesc struct {
	Width          uint32
	Height         uint32
	MipLevels      uint32
	ArraySize      uint32
	Format         uint32
	SampleDesc     d3d11SampleDesc
	Usage          uint32
	BindFlags      uint32
	CPUAccessFlags uint32
	MiscFlags      uint32
}

// d3d11MappedSubresource mirrors D3D11_MAPPED_SUBRESOURCE.
type d3d11MappedSubresource struct {
	pData      *byte
	RowPitch   uint32
	DepthPitch uint32
}

// dxgiOutputDesc mirrors DXGI_OUTPUT_DESC.
type dxgiOutputDesc struct {
	DeviceName [32]uint16
	Coords     struct {
		Left, Top, Right, Bottom int32
	}
	AttachedToDesktop uint32
	Rotation          uint32
	Monitor           uintptr
}

// dxgiOutDuplFrameInfo mirrors DXGI_OUTDUPL_FRAME_INFO.
type dxgiOutDuplFrameInfo struct {
	LastPresentTime           int64
	LastMouseUpdateTime       int64
	AccumulatedFrames         uint32
	RectsCoalesced            uint32
	ProtectedContentMaskedOut uint32
	PointerPosition           struct {
		Position struct {
			X, Y int32
		}
		Visible uint32
	}
	TotalMetadataBufferSize uint32
	PointerShapeBufferSize  uint32
}

// releaseCOM releases a COM interface pointer when it is non-zero.
func releaseCOM(obj uintptr) {
	if obj != 0 {
		call3(slot(obj, iRelease), obj, 0, 0)
	}
}

// queryInterface calls QueryInterface on a COM object.
func queryInterface(obj uintptr, iid *guid, out *uintptr) uintptr {
	hr, _, _ := syscall.SyscallN(slot(obj, iQueryInterface), obj, uintptr(unsafe.Pointer(iid)), uintptr(unsafe.Pointer(out)))
	return hr
}

// call4/call5 are small helpers for COM methods with four/five arguments.
func call4(a, b, c, e, f uintptr) uintptr {
	r, _, _ := syscall.SyscallN(a, b, c, e, f)
	return r
}
func call5(a, b, c, e, f, g uintptr) uintptr {
	r, _, _ := syscall.SyscallN(a, b, c, e, f, g)
	return r
}

// dxgiCapturer captures the desktop through DXGI Desktop Duplication. It keeps
// a D3D11 device and the output duplication interface alive between grabs.
type dxgiCapturer struct {
	device  uintptr // ID3D11Device
	context uintptr // ID3D11DeviceContext
	dupl    uintptr // IDXGIOutputDuplication
	w, h    int
	prev    []byte
}

func (d *dxgiCapturer) ok() bool { return d.device != 0 && d.dupl != 0 }

func (d *dxgiCapturer) dispose() {
	releaseCOM(d.dupl)
	releaseCOM(d.context)
	releaseCOM(d.device)
	d.device, d.context, d.dupl = 0, 0, 0
	d.w, d.h = 0, 0
}

// build creates the D3D11 device, finds the primary output, and opens a
// desktop duplication interface. It tries hardware first, then WARP, so it
// works on servers and headless sessions as long as Desktop Duplication is
// supported.
func (d *dxgiCapturer) build() error {
	d.dispose()
	fail := errors.New("dxgi capture unavailable")
	if d3d11Create.Find() != nil {
		return fail
	}

	var device uintptr
	var context uintptr
	var featureLevel uint32
	// D3D_DRIVER_TYPE_HARDWARE = 1, D3D_DRIVER_TYPE_WARP = 5.
	for _, dt := range []uintptr{1, 5} {
		hr, _, _ := d3d11Create.Call(
			0, // adapter (default)
			dt,
			0, // software module
			d3d11CreateDeviceBgra,
			0, // feature levels
			0, // feature level count
			d3d11SdkVersion,
			uintptr(unsafe.Pointer(&device)),
			uintptr(unsafe.Pointer(&featureLevel)),
			uintptr(unsafe.Pointer(&context)),
		)
		if hr == 0 && device != 0 {
			break
		}
		device, context = 0, 0
	}
	if device == 0 {
		return fail
	}

	var dxgiDevice uintptr
	if hr := queryInterface(device, &iidIDXGIDevice, &dxgiDevice); hr != 0 || dxgiDevice == 0 {
		releaseCOM(device)
		releaseCOM(context)
		return fail
	}
	defer releaseCOM(dxgiDevice)

	var adapter uintptr
	if hr := call3(slot(dxgiDevice, iDXGIDeviceGetAdapter), dxgiDevice, uintptr(unsafe.Pointer(&adapter)), 0); hr != 0 || adapter == 0 {
		releaseCOM(device)
		releaseCOM(context)
		return fail
	}
	defer releaseCOM(adapter)

	var output uintptr
	if hr := call3(slot(adapter, iDXGIAdapterEnumOutputs), adapter, 0, uintptr(unsafe.Pointer(&output))); hr != 0 || output == 0 {
		releaseCOM(device)
		releaseCOM(context)
		return fail
	}
	defer releaseCOM(output)

	var desc dxgiOutputDesc
	call3(slot(output, iDXGIOutputGetDesc), output, uintptr(unsafe.Pointer(&desc)), 0)
	w := int(desc.Coords.Right - desc.Coords.Left)
	h := int(desc.Coords.Bottom - desc.Coords.Top)
	if w <= 0 || h <= 0 {
		releaseCOM(device)
		releaseCOM(context)
		return fail
	}

	var output1 uintptr
	if hr := queryInterface(output, &iidIDXGIOutput1, &output1); hr != 0 || output1 == 0 {
		releaseCOM(device)
		releaseCOM(context)
		return fail
	}
	defer releaseCOM(output1)

	var dupl uintptr
	if hr := call3(slot(output1, iDXGIOutput1DuplicateOutput), output1, device, uintptr(unsafe.Pointer(&dupl))); hr != 0 || dupl == 0 {
		Warn("DuplicateOutput failed: hr=0x%x", hr)
		releaseCOM(device)
		releaseCOM(context)
		return fail
	}

	d.device = device
	d.context = context
	d.dupl = dupl
	d.w, d.h = w, h
	Info("dxgi capture device ready: %dx%d", w, h)
	return nil
}

// grab copies the latest desktop frame into dst (BGRA, top-down, stride dw*4).
// It returns true when the frame differs from the previous one. A timeout with
// no new frame returns false and a nil error, matching the pacing expected by
// the caller.
func (d *dxgiCapturer) grab(dst []byte, dw, dh int) (bool, error) {
	fail := errors.New("dxgi capture failed")
	if !d.ok() || d.w != dw || d.h != dh {
		if err := d.build(); err != nil {
			return false, err
		}
		d.prev = make([]byte, 0)
	}

	var info dxgiOutDuplFrameInfo
	var resource uintptr
	hr := call4(slot(d.dupl, iDXGIOutputDuplicationAcquireNextFrame), d.dupl, 500, uintptr(unsafe.Pointer(&info)), uintptr(unsafe.Pointer(&resource)))
	if hr == dxgiErrorWaitTimeout {
		return false, nil
	}
	if hr == dxgiErrorAccessLost || hr == dxgiErrorSessionDisconnected {
		Warn("dxgi access lost, will rebuild: hr=0x%x", hr)
		d.dispose()
		return false, fail
	}
	if hr != 0 {
		Warn("AcquireNextFrame failed: hr=0x%x", hr)
		d.dispose()
		return false, fail
	}
	defer releaseCOM(resource)
	defer call3(slot(d.dupl, iDXGIOutputDuplicationReleaseFrame), d.dupl, 0, 0)

	if resource == 0 {
		return false, nil
	}

	var tex uintptr
	if hr := queryInterface(resource, &iidID3D11Texture2D, &tex); hr != 0 || tex == 0 {
		return false, fail
	}
	defer releaseCOM(tex)

	var desc d3d11Texture2DDesc
	call3(slot(tex, iD3D11Texture2DGetDesc), tex, uintptr(unsafe.Pointer(&desc)), 0)

	stagingDesc := desc
	stagingDesc.Usage = d3d11UsageStaging
	stagingDesc.BindFlags = 0
	stagingDesc.CPUAccessFlags = d3d11CpuAccessRead
	stagingDesc.MiscFlags = 0
	stagingDesc.MipLevels = 1
	stagingDesc.ArraySize = 1
	stagingDesc.SampleDesc.Count = 1
	stagingDesc.SampleDesc.Quality = 0

	var staging uintptr
	if hr := call4(slot(d.device, iD3D11CreateTexture2D), d.device, uintptr(unsafe.Pointer(&stagingDesc)), 0, uintptr(unsafe.Pointer(&staging))); hr != 0 || staging == 0 {
		return false, fail
	}
	defer releaseCOM(staging)

	call3(slot(d.context, iD3D11CopyResource), d.context, staging, tex)

	var mapped d3d11MappedSubresource
	// D3D11_MAP_READ = 1
	hr, _, _ = syscall.SyscallN(slot(d.context, iD3D11Map), d.context, staging, 0, 1, 0, uintptr(unsafe.Pointer(&mapped)))
	if hr != 0 {
		Warn("dxgi Map failed: hr=0x%x", hr)
		return false, fail
	}
	defer call3(slot(d.context, iD3D11Unmap), d.context, staging, 0)

	row := dw * 4
	pitch := int(mapped.RowPitch)
	if pitch < row {
		row = pitch
	}
	if dh > d.h {
		dh = d.h
	}
	src := unsafe.Slice(mapped.pData, pitch*d.h)
	changed := false
	for y := 0; y < dh; y++ {
		a := dst[y*row : y*row+row]
		b := src[y*pitch : y*pitch+row]
		if !changed && !bytes.Equal(a, b) {
			changed = true
		}
		copy(a, b)
	}

	if !changed {
		Debug("dxgi frame unchanged (stale echo)")
		return false, nil
	}
	d.prev = append(d.prev[:0], dst...)
	return true, nil
}
