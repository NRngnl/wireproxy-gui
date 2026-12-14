package application

import (
	"strconv"
	"testing"
	"time"
)

func TestLogsKeepNewestEntriesInOrder(t *testing.T) {
	service := New(&fakeRepository{}, &fakeCodec{}, nil)
	t.Cleanup(service.cancel)
	if service.Logs("demo") != nil {
		t.Fatal("logs for unknown profile should be nil")
	}
	total := maxLogEntries + 5
	for i := range total {
		service.mu.Lock()
		service.appendLogLocked("demo", time.Now(), "line "+strconv.Itoa(i))
		service.mu.Unlock()
	}
	logs := service.Logs("demo")
	if len(logs) != maxLogEntries {
		t.Fatalf("len(logs) = %d, want %d", len(logs), maxLogEntries)
	}
	for i, entry := range logs {
		want := "line " + strconv.Itoa(total-maxLogEntries+i)
		if entry.Message != want {
			t.Fatalf("logs[%d] = %q, want %q", i, entry.Message, want)
		}
	}
	service.mu.Lock()
	capacity := cap(service.logs["demo"].entries)
	service.mu.Unlock()
	if capacity > maxLogEntries+maxLogEntries/8 {
		t.Fatalf("log ring capacity = %d, want close to %d", capacity, maxLogEntries)
	}
	logs[0].Message = "mutated"
	if service.Logs("demo")[0].Message == "mutated" {
		t.Fatal("Logs returned a view into internal state")
	}
}
