// Package testonly is imported only by app's in-package test.
package testonly

import "testing"

// Check does nothing.
func Check(*testing.T) {}
