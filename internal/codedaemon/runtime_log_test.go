package codedaemon

import (
	"strings"
	"testing"
)

func TestRuntimeLogWriterSamplesMaxWrites(t *testing.T) {
	queue := make(chan runtimeLogLine, 10)
	logWriter := &runtimeLogWriter{stream: "stdout", queue: queue, maxWrites: 2}
	for range 5 {
		if written, err := logWriter.Write([]byte("line")); written != 4 || err != nil {
			t.Fatalf("Write = %d, %v", written, err)
		}
	}
	if len(queue) != 2 {
		t.Fatalf("sampled %d writes, want 2", len(queue))
	}
}

func TestRuntimeLogWriterCutsLongWrites(t *testing.T) {
	queue := make(chan runtimeLogLine, 1)
	logWriter := &runtimeLogWriter{stream: "stderr", queue: queue, maxWrites: 1}
	payload := []byte(strings.Repeat("a", 1024) + strings.Repeat("b", 1024))
	if written, err := logWriter.Write(payload); written != len(payload) || err != nil {
		t.Fatalf("Write = %d, %v", written, err)
	}
	if line := <-queue; line.text != string(payload[:1024]) {
		t.Fatalf("queued %d bytes, want the first 1024", len(line.text))
	}
}
