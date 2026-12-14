package application

import (
	"strconv"
	"testing"
	"time"

	"github.com/NRngnl/wireproxy-gui/internal/connection"
	"github.com/NRngnl/wireproxy-gui/internal/profile"
)

func newBenchService(b *testing.B, count int) (*Service, []profile.Profile) {
	b.Helper()
	profiles := make([]profile.Profile, 0, count)
	for i := range count {
		profiles = append(profiles, profile.New("bench-"+strconv.Itoa(i), sampleWG, 20000+i))
	}
	service := New(&fakeRepository{profiles: profiles}, &fakeCodec{}, nil)
	b.Cleanup(service.cancel)
	err := service.Load()
	if err != nil {
		b.Fatal(err)
	}
	return service, profiles
}

func BenchmarkServiceRuntimeEventLogChurn(b *testing.B) {
	service, profiles := newBenchService(b, 8)
	event := connection.Event{Type: connection.EventLog, ProfileID: profiles[7].ID, Message: "udp associate relay error", At: time.Now()}
	for range maxLogEntries {
		service.handleRuntimeEvent(event)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		service.handleRuntimeEvent(event)
	}
}

func BenchmarkServiceRuntimeEventLogChurnParallel(b *testing.B) {
	service, profiles := newBenchService(b, 8)
	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		i := 0
		for pb.Next() {
			service.handleRuntimeEvent(connection.Event{Type: connection.EventLog, ProfileID: profiles[i%len(profiles)].ID, Message: "relay error", At: time.Now()})
			i++
		}
	})
}

func BenchmarkServiceLogsSnapshot(b *testing.B) {
	service, profiles := newBenchService(b, 1)
	for i := range maxLogEntries + maxLogEntries/3 {
		service.handleRuntimeEvent(connection.Event{Type: connection.EventLog, ProfileID: profiles[0].ID, Message: "line " + strconv.Itoa(i), At: time.Now()})
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if len(service.Logs(profiles[0].ID)) != maxLogEntries {
			b.Fatal("unexpected log length")
		}
	}
}
