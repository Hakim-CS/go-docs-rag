// Package internalonly exports nothing: it is imported for its side effect.
package internalonly

func init() { register() }

func register() {}
