// Package exttest is imported only by app's external test.
package exttest

import "testing"

// Check calls f.
func Check(_ *testing.T, f func()) { f() }
