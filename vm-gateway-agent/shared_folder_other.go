//go:build !linux

package main

func shareNewEntries(string, int, int) error { return nil }
