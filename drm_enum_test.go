package drm

import (
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"sync"
	"testing"
)

// fakeCard models one /dev/dri/cardN node for the enumeration tests.
type fakeCard struct {
	version Version
	fail    bool // GetVersion fails (card unreadable / removed mid-enumeration)
}

// enumHarness replaces /dev/dri with a temp directory and GetVersion with a
// fake. It records every descriptor the enumeration opens so platform-specific
// tests can confirm each one is closed again (see drm_fd_linux_test.go).
type enumHarness struct {
	t     *testing.T
	dir   string
	mu    sync.Mutex
	cards map[int]fakeCard

	openedMu sync.Mutex
	opened   map[*os.File]struct{}
	opens    int // total open events
}

func newEnumHarness(t *testing.T) *enumHarness {
	t.Helper()
	h := &enumHarness{
		dir:    t.TempDir(),
		cards:  map[int]fakeCard{},
		opened: map[*os.File]struct{}{},
	}

	origDir := driDir
	origRead := readVersion
	driDir = h.dir
	readVersion = h.fakeReadVersion
	t.Cleanup(func() {
		driDir = origDir
		readVersion = origRead
	})
	return h
}

func (h *enumHarness) addCard(id int, v Version) {
	h.mu.Lock()
	h.cards[id] = fakeCard{version: v}
	h.mu.Unlock()
	h.touch("card" + strconv.Itoa(id))
}

func (h *enumHarness) addFailingCard(id int) {
	h.mu.Lock()
	h.cards[id] = fakeCard{version: Version{Name: "broken"}, fail: true}
	h.mu.Unlock()
	h.touch("card" + strconv.Itoa(id))
}

// addNode creates an arbitrary directory entry, used for non-card names.
func (h *enumHarness) addNode(name string) { h.touch(name) }

func (h *enumHarness) touch(name string) {
	path := filepath.Join(h.dir, name)
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0600)
	if err != nil {
		h.t.Fatalf("create fake node %s: %v", path, err)
	}
	f.Close()
}

func (h *enumHarness) fakeReadVersion(f *os.File) (Version, error) {
	h.openedMu.Lock()
	h.opened[f] = struct{}{}
	h.opens++
	h.openedMu.Unlock()

	id := cardIDFromPath(f.Name())
	h.mu.Lock()
	card := h.cards[id]
	h.mu.Unlock()

	if card.fail {
		return Version{}, errors.New("simulated version read failure")
	}
	return card.version, nil
}

func (h *enumHarness) openEvents() int {
	h.openedMu.Lock()
	defer h.openedMu.Unlock()
	return h.opens
}

// cardIDFromPath extracts N from a path ending in cardN.
func cardIDFromPath(path string) int {
	base := filepath.Base(path)
	id, _ := strconv.Atoi(base[len("card"):])
	return id
}

func TestParseCardID(t *testing.T) {
	cases := []struct {
		name string
		id   int
		ok   bool
	}{
		{"card0", 0, true},
		{"card12", 12, true},
		{"card01", 1, true}, // leading zero is still all decimal digits
		{"card", 0, false},
		{"card0a", 0, false},
		{"cardX", 0, false},
		{"renderD128", 0, false},
		{"controlD64", 0, false},
		{"card10_bak", 0, false},
		{"acard0", 0, false},
		{"", 0, false},
	}
	for _, tc := range cases {
		id, ok := parseCardID(tc.name)
		if ok != tc.ok || (ok && id != tc.id) {
			t.Errorf("parseCardID(%q) = (%d,%v), want (%d,%v)",
				tc.name, id, ok, tc.id, tc.ok)
		}
	}
}

func TestListDevicesSkipsNonCardNodes(t *testing.T) {
	h := newEnumHarness(t)
	h.addCard(0, Version{Name: "i915", Major: 1, Minor: 6, Patch: 1})
	h.addNode("renderD128")
	h.addNode("controlD64")
	h.addNode("card0a")
	h.addNode("card_bak")

	devs := ListDevices()
	if len(devs) != 1 {
		t.Fatalf("expected exactly 1 device, got %d: %+v", len(devs), devs)
	}
	if devs[0].Name != "i915" {
		t.Errorf("unexpected device name %q", devs[0].Name)
	}
}

func TestListDevicesContents(t *testing.T) {
	h := newEnumHarness(t)
	h.addCard(0, Version{Name: "i915", Major: 1, Minor: 2, Patch: 3})
	h.addCard(1, Version{Name: "amdgpu", Major: 4, Minor: 5, Patch: 6})
	h.addNode("renderD128")

	devs := ListDevices()
	if len(devs) != 2 {
		t.Fatalf("expected 2 devices, got %d", len(devs))
	}
	names := []string{devs[0].Name, devs[1].Name}
	sort.Strings(names)
	if names[0] != "amdgpu" || names[1] != "i915" {
		t.Fatalf("unexpected device set: %v", names)
	}
}

func TestFailingCardOmittedButOthersSurvive(t *testing.T) {
	h := newEnumHarness(t)
	h.addCard(0, Version{Name: "i915", Major: 1})
	h.addFailingCard(1)
	h.addCard(2, Version{Name: "amdgpu", Major: 9})

	devs := ListDevices()
	if len(devs) != 2 {
		t.Fatalf("expected the failing card to be dropped, got %d: %+v", len(devs), devs)
	}
	for _, d := range devs {
		if d.Name == "broken" {
			t.Fatal("failing card must not appear in results")
		}
	}
}

func TestAvailableAndListDevicesConsistent(t *testing.T) {
	h := newEnumHarness(t)
	want := Version{Name: "i915", Major: 7, Minor: 8, Patch: 9}
	h.addCard(0, want)
	h.addCard(1, Version{Name: "amdgpu", Major: 1})

	avail, err := Available()
	if err != nil {
		t.Fatalf("Available: %v", err)
	}
	var listed Version
	for _, d := range ListDevices() {
		if d.Name == want.Name {
			listed = d
		}
	}
	if listed.Name == "" {
		t.Fatal("card0 missing from ListDevices")
	}
	if avail.Name != listed.Name ||
		avail.Major != listed.Major ||
		avail.Minor != listed.Minor ||
		avail.Patch != listed.Patch {
		t.Errorf("Available=%+v disagrees with ListDevices card0=%+v", avail, listed)
	}
	if avail.Major != want.Major || avail.Minor != want.Minor ||
		avail.Patch != want.Patch || avail.Name != want.Name {
		t.Errorf("Available returned %+v, want %+v", avail, want)
	}
}

func TestListDevicesMissingDirectory(t *testing.T) {
	origDir := driDir
	driDir = filepath.Join(t.TempDir(), "does-not-exist")
	t.Cleanup(func() { driDir = origDir })

	if devs := ListDevices(); devs != nil {
		t.Errorf("expected nil slice for missing directory, got %+v", devs)
	}
}
