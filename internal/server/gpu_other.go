//go:build !windows

package server

func gpuAdapters() ([]gpuAdapter, error) { return nil, nil }
