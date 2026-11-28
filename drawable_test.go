package eff

import (
	"sync"
	"testing"
)

func TestAddRemoveChild(t *testing.T) {
	var tests = []struct {
		child      Drawable
		shouldFail bool
	}{
		{child: nil, shouldFail: true},
		{child: &drawable{}, shouldFail: false},
	}

	d := &drawable{}

	// Exercise concurrent reads against mutations. The goroutine keeps its own
	// stable reference so it never races with the nil-receiver check below.
	readTarget := d
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		readTarget.Children()
	}()

	// Remove a child before adding
	if err := d.RemoveChild(&drawable{}); err == nil {
		t.Fatal("removing a child that was never added should fail")
	}

	var expected int
	for _, test := range tests {
		if err := d.AddChild(test.child); test.shouldFail != (err != nil) {
			t.Fatal(err)
		}

		// If the test is suppose to pass then increment expected
		if !test.shouldFail {
			expected++
		}
	}

	// Verify the children were added
	children := d.Children()
	if len(children) != expected {
		t.Fatal("The number of children should match the total children added")
	}

	// Now remove the children
	for _, test := range tests {
		if err := d.RemoveChild(test.child); test.shouldFail != (err != nil) {
			t.Fatal(err)
		}
	}

	wg.Wait()

	// A nil drawable receiver must reject AddChild without panicking.
	var nilDrawable *drawable
	if err := nilDrawable.AddChild(&drawable{}); err == nil {
		t.Fatal("AddChild on a nil drawable should return an error")
	}
}
