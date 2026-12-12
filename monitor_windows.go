package main

import (
	"sync"
	"syscall"
	"unsafe"
)

type machineLoad struct {
	mu          sync.Mutex
	idle, total uint64
}

func (m *machineLoad) sample() map[string]int {
	m.mu.Lock()
	defer m.mu.Unlock()
	result := map[string]int{}
	dll := syscall.NewLazyDLL("kernel32.dll")
	var idle, kernel, user uint64
	if ok, _, _ := dll.NewProc("GetSystemTimes").Call(uintptr(unsafe.Pointer(&idle)), uintptr(unsafe.Pointer(&kernel)), uintptr(unsafe.Pointer(&user))); ok != 0 {
		total := kernel + user
		if m.total != 0 && total > m.total && idle >= m.idle && idle-m.idle <= total-m.total {
			result["cpu"] = int(100 * (total - m.total - (idle - m.idle)) / (total - m.total))
		}
		m.idle, m.total = idle, total
	}
	var memory struct {
		Length, Load uint32
		Counters     [7]uint64
	}
	memory.Length = uint32(unsafe.Sizeof(memory))
	if ok, _, _ := dll.NewProc("GlobalMemoryStatusEx").Call(uintptr(unsafe.Pointer(&memory))); ok != 0 {
		result["memory"] = int(memory.Load)
	}
	return result
}
