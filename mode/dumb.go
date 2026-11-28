package mode

import (
	"fmt"
	"os"
)

// DumbFramebuffer bundles a dumb buffer with the framebuffer object that wraps
// it. It owns both the dumb buffer handle (kernel-allocated, mappable memory)
// and the framebuffer id returned by AddFB, and is the only object a caller
// needs to tear the whole thing down again.
//
// A *DumbFramebuffer returned without error holds live kernel resources until
// Destroy is called. Destroy is idempotent: calling it more than once, or on a
// fully released buffer, is a no-op that returns nil.
type DumbFramebuffer struct {
	file *os.File

	// FB describes the dumb buffer (handle, pitch, size, ...).
	FB *FB
	// ID is the framebuffer id returned by AddFB; zero until AddFB succeeds.
	ID uint32

	// Offset is the fake mmap offset returned by MapDumb; zero until the
	// mapping request succeeds.
	Offset uint64
	// Mapped reports whether MapDumb succeeded.
	Mapped bool

	destroyed bool
}

// NewDumbFramebuffer runs the full creation sequence against file:
//
//  1. CreateDumb allocates the dumb buffer,
//  2. AddFB registers a framebuffer on top of it,
//  3. MapDumb retrieves the offset needed to mmap the buffer.
//
// If AddFB or MapDumb fails, the dumb buffer created in step 1 is destroyed
// before returning, so a failed call never leaks kernel memory. The returned
// error is the original failure; cleanup errors (if any) are appended to it
// rather than swallowed. On success the returned *DumbFramebuffer must be
// released with Destroy.
func NewDumbFramebuffer(file *os.File, width, height uint16, depth, bpp uint32) (*DumbFramebuffer, error) {
	fb, err := CreateFB(file, width, height, bpp)
	if err != nil {
		return nil, fmt.Errorf("drm: create dumb buffer failed: %v", err)
	}

	dfb := &DumbFramebuffer{
		file: file,
		FB:   fb,
	}

	fbID, err := AddFB(file, width, height, uint8(depth), uint8(bpp), fb.Pitch, fb.Handle)
	if err != nil {
		// The dumb buffer exists but the framebuffer does not: destroy the
		// buffer so a failed setup leaves nothing behind.
		if destroyErr := DestroyDumb(file, fb.Handle); destroyErr != nil {
			return nil, fmt.Errorf("drm: add framebuffer failed: %v (and cleanup of dumb buffer handle %d failed: %v)",
				err, fb.Handle, destroyErr)
		}
		return nil, fmt.Errorf("drm: add framebuffer failed: %v", err)
	}
	dfb.ID = fbID

	offset, err := MapDumb(file, fb.Handle)
	if err != nil {
		// Both the framebuffer and the dumb buffer now exist; release both,
		// reporting any teardown error alongside the original failure.
		if rmErr := RmFB(file, dfb.ID); rmErr != nil {
			err = fmt.Errorf("%v (and remove framebuffer %d failed: %v)", err, dfb.ID, rmErr)
		}
		if destroyErr := DestroyDumb(file, fb.Handle); destroyErr != nil {
			err = fmt.Errorf("%v (and destroy dumb buffer handle %d failed: %v)", err, fb.Handle, destroyErr)
		}
		dfb.destroyed = true
		return nil, fmt.Errorf("drm: map dumb buffer failed: %v", err)
	}
	dfb.Offset = offset
	dfb.Mapped = true

	return dfb, nil
}

// Destroy releases every kernel resource owned by the framebuffer: the
// framebuffer id (RmFB) and the dumb buffer (DestroyDumb). Both operations are
// always attempted and neither error is swallowed: if either fails the
// combined error is returned so callers can observe it. On success all
// resources are gone and a subsequent call is a no-op.
//
// Destroy does not close the underlying *os.File, which the caller owns.
func (dfb *DumbFramebuffer) Destroy() error {
	if dfb == nil || dfb.destroyed {
		return nil
	}

	var errs []error

	// The framebuffer id only exists once AddFB succeeded.
	if dfb.ID != 0 {
		if err := RmFB(dfb.file, dfb.ID); err != nil {
			errs = append(errs, fmt.Errorf("drm: remove framebuffer %d failed: %v", dfb.ID, err))
		}
	}

	if dfb.FB != nil {
		if err := DestroyDumb(dfb.file, dfb.FB.Handle); err != nil {
			errs = append(errs, fmt.Errorf("drm: destroy dumb buffer handle %d failed: %v", dfb.FB.Handle, err))
		}
	}

	dfb.destroyed = true
	return joinErrors(errs)
}

// joinErrors combines the given non-nil errors, returning nil when there are
// none. A local helper keeps the package buildable on the Go 1.7 era toolchain
// listed in CI, where errors.Join does not exist.
func joinErrors(errs []error) error {
	switch len(errs) {
	case 0:
		return nil
	case 1:
		return errs[0]
	}

	msg := errs[0].Error()
	for _, err := range errs[1:] {
		msg += "; " + err.Error()
	}
	return fmt.Errorf("%s", msg)
}
