package drm

import (
	"bytes"
	"fmt"
	"io/ioutil"
	"os"
	"strconv"
	"unsafe"

	"github.com/NeowayLabs/drm/ioctl"
)

type (
	version struct {
		Major   int32
		Minor   int32
		Patch   int32
		namelen int64
		name    uintptr
		datelen int64
		date    uintptr
		desclen int64
		desc    uintptr
	}

	// Version of DRM driver
	Version struct {
		version

		Major, Minor, Patch int32
		Name                string // Name of the driver (eg.: i915)
		Date                string
		Desc                string
	}
)

const (
	driPath = "/dev/dri"
)

// driDir is the directory scanned/opened for DRM devices. It defaults to the
// real /dev/dri and is a variable only so tests can redirect it to a temporary
// directory that mimics /dev/dri. All device-open helpers go through it.
// Reads are safe for concurrent use; it must not be mutated while an
// enumeration or open is in progress.
var driDir = driPath

// readVersion is the function used to query a card's driver version. It is an
// indirect call to GetVersion so tests can substitute a fake and exercise the
// enumeration/cleanup logic without a real GPU. In production it is GetVersion.
var readVersion = GetVersion

func Available() (Version, error) {
	return versionOfCard(0)
}

// versionOfCard opens the card identified by id, reads its driver version and
// always closes the underlying file descriptor before returning. It is the
// single code path shared by Available and ListDevices so that both report the
// same Name/Major/Minor/Patch for a given card. A card that disappears or fails
// to answer the version ioctl produces an error and no descriptor leak.
func versionOfCard(id int) (Version, error) {
	f, err := OpenCard(id)
	if err != nil {
		// handle backward linux compat?
		// check /proc/dri/0 ?
		return Version{}, err
	}
	defer f.Close()
	return readVersion(f)
}

func OpenCard(n int) (*os.File, error) {
	return open(fmt.Sprintf("%s/card%d", driDir, n))
}

func OpenControlDev(n int) (*os.File, error) {
	return open(fmt.Sprintf("%s/controlD%d", driDir, n))
}

func OpenRenderDev(n int) (*os.File, error) {
	return open(fmt.Sprintf("%s/renderD%d", driDir, n))
}

func open(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDWR, 0)
}

func GetVersion(file *os.File) (Version, error) {
	var (
		name, date, desc []byte
	)

	version := &version{}
	err := ioctl.Do(uintptr(file.Fd()), uintptr(IOCTLVersion),
		uintptr(unsafe.Pointer(version)))
	if err != nil {
		return Version{}, err
	}

	if version.namelen > 0 {
		name = make([]byte, version.namelen+1)
		version.name = uintptr(unsafe.Pointer(&name[0]))
	}

	if version.datelen > 0 {
		date = make([]byte, version.datelen+1)
		version.date = uintptr(unsafe.Pointer(&date[0]))
	}
	if version.desclen > 0 {
		desc = make([]byte, version.desclen+1)
		version.desc = uintptr(unsafe.Pointer(&desc[0]))
	}

	err = ioctl.Do(uintptr(file.Fd()), uintptr(IOCTLVersion),
		uintptr(unsafe.Pointer(version)))
	if err != nil {
		return Version{}, err
	}

	// remove C null byte at end
	name = name[:version.namelen]
	date = date[:version.datelen]
	desc = desc[:version.desclen]

	nozero := func(r rune) bool {
		if r == 0 {
			return true
		} else {
			return false
		}
	}

	v := Version{
		version: *version,
		Major:   version.Major,
		Minor:   version.Minor,
		Patch:   version.Patch,

		Name: string(bytes.TrimFunc(name, nozero)),
		Date: string(bytes.TrimFunc(date, nozero)),
		Desc: string(bytes.TrimFunc(desc, nozero)),
	}

	return v, nil
}

// parseCardID reports whether name is strictly the literal "card" followed by
// one or more decimal digits (e.g. "card0", "card12") and, when it is, returns
// the numeric id. renderD/controlD nodes and anything with a non-digit suffix
// are rejected.
func parseCardID(name string) (int, bool) {
	const prefix = "card"
	if len(name) <= len(prefix) || name[:len(prefix)] != prefix {
		return 0, false
	}

	idstr := name[len(prefix):]
	for _, r := range idstr {
		if r < '0' || r > '9' {
			return 0, false
		}
	}

	id, err := strconv.Atoi(idstr)
	if err != nil {
		return 0, false
	}
	return id, true
}

// ListDevices enumerates every /dev/dri/cardN node. Only names that are exactly
// "card" plus a decimal number are considered; renderD, controlD and malformed
// entries are skipped. Each accepted device is opened, queried for its version
// and closed again - regardless of whether the version query succeeds. A card
// that is removed mid-enumeration or that fails the version query is simply
// omitted from the result; it never aborts the enumeration of the remaining
// cards and never leaks a file descriptor. The function holds no shared
// mutable state and is safe for concurrent use, including concurrent dumb
// buffer operations on the same card (each call opens and owns its own
// descriptor).
func ListDevices() []Version {
	var devices []Version
	files, err := ioutil.ReadDir(driDir)
	if err != nil {
		return devices
	}

	for _, finfo := range files {
		id, ok := parseCardID(finfo.Name())
		if !ok {
			continue
		}

		// versionOfCard opens the descriptor and guarantees it is closed on
		// every return path, including a failed GetVersion. A failure here
		// only drops this card from the result.
		dev, err := versionOfCard(id)
		if err != nil {
			continue
		}
		devices = append(devices, dev)
	}

	return devices
}
