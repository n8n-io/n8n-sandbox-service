package codedaemon

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func taskRequest(t *testing.T, spec string, files map[string]string) *http.Request {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	if err := mw.WriteField("spec", spec); err != nil {
		t.Fatal(err)
	}
	for name, contents := range files {
		part, err := mw.CreateFormFile("input", name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(part, contents); err != nil {
			t.Fatal(err)
		}
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodPost, "/tasks", &body)
	request.Header.Set("Content-Type", mw.FormDataContentType())
	return request
}

func expectTaskRejection(t *testing.T, body io.Reader, status int, reason, message string) {
	t.Helper()
	var rejection struct {
		Error  string `json:"error"`
		Code   int    `json:"code"`
		Reason string `json:"reason"`
	}
	if err := json.NewDecoder(body).Decode(&rejection); err != nil {
		t.Fatal(err)
	}
	if rejection.Code != status || rejection.Reason != reason || rejection.Error != message {
		t.Fatalf("unexpected task rejection: %+v", rejection)
	}
}

func TestAdmissionAcceptsLongestTaskID(t *testing.T) {
	daemon := New(Config{MaxConcurrency: 1})
	request := taskRequest(t, `{"taskId":"`+strings.Repeat("x", 128)+`","timeoutMs":60000}`, nil)
	task, mr := daemon.admit(httptest.NewRecorder(), request)
	if mr == nil {
		t.Fatal("spec with the longest task ID was not admitted")
	}
	task.end()
}

func TestAdmissionRejectsInvalidSpec(t *testing.T) {
	for name, spec := range map[string]string{
		"missing timeout":  `{"taskId":"missing"}`,
		"zero timeout":     `{"taskId":"zero","timeoutMs":0}`,
		"negative timeout": `{"taskId":"negative","timeoutMs":-1}`,
		"invalid task ID":  `{"taskId":"bad/id","timeoutMs":60000}`,
		"invalid JSON":     `{"taskId":`,
	} {
		t.Run(name, func(t *testing.T) {
			daemon := New(Config{MaxConcurrency: 1})
			recorder := httptest.NewRecorder()
			if _, mr := daemon.admit(recorder, taskRequest(t, spec, nil)); mr != nil || recorder.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want %d", recorder.Code, http.StatusBadRequest)
			}
			expectTaskRejection(t, recorder.Body, recorder.Code, "invalid", "invalid task spec")
			if len(daemon.lanes) != 0 || len(daemon.tasks.tasksByID) != 0 {
				t.Fatalf("rejected spec reserved %d lanes and %d task IDs", len(daemon.lanes), len(daemon.tasks.tasksByID))
			}
		})
	}
}

func TestAdmissionRejectsBeforeReadingInputPart(t *testing.T) {
	daemon := New(Config{MaxConcurrency: 1})
	request := taskRequest(t, `{"taskId":"first","timeoutMs":60000}`, nil)
	first, mr := daemon.admit(httptest.NewRecorder(), request)
	if mr == nil {
		t.Fatal("first request was not admitted")
	}
	const boundary = "test-boundary"
	// Send only enough of the body to finish the first part. An attempt to
	// advance to the input part would have to read the withheld data.
	body := io.MultiReader(strings.NewReader("--"+boundary+"\r\nContent-Disposition: form-data; name=\"spec\"\r\n\r\n{\"taskId\":\"second\",\"timeoutMs\":60000}\r\n--"+boundary+"\r\n"), failRead{t})
	request = httptest.NewRequest(http.MethodPost, "/tasks", body)
	request.Header.Set("Content-Type", "multipart/form-data; boundary="+boundary)
	recorder := httptest.NewRecorder()
	if _, mr := daemon.admit(recorder, request); mr != nil || recorder.Code != http.StatusTooManyRequests {
		t.Fatalf("saturated admission status = %d", recorder.Code)
	}
	expectTaskRejection(t, recorder.Body, recorder.Code, "sandbox_full", "no free lane")
	first.end()
	request = taskRequest(t, `{"taskId":"second","timeoutMs":60000}`, nil)
	second, mr := daemon.admit(httptest.NewRecorder(), request)
	if mr == nil {
		t.Fatal("released lane was not reusable")
	}
	second.end()
}

func TestAdmissionClosesHTTP1ConnectionWithUnfinishedUpload(t *testing.T) {
	const boundary = "test-boundary"
	for _, tc := range []struct {
		name   string
		body   string
		status int
	}{
		{"oversized spec", strings.Repeat("x", 2*maxSpecBytes), http.StatusBadRequest},
		{"saturated", "{\"taskId\":\"second\",\"timeoutMs\":60000}\r\n--" + boundary + "\r\n", http.StatusTooManyRequests},
		{"local client", "{\"taskId\":\"local\",\"timeoutMs\":60000}\r\n--" + boundary + "\r\n", http.StatusForbidden},
		{"draining", "{\"taskId\":\"late\",\"timeoutMs\":60000}\r\n--" + boundary + "\r\n", http.StatusGone},
	} {
		t.Run(tc.name, func(t *testing.T) {
			daemon := New(Config{MaxConcurrency: 1})
			if tc.status == http.StatusTooManyRequests {
				daemon.lanes <- struct{}{}
			}
			var handler http.Handler = http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				if task, mr := daemon.admit(writer, request); mr != nil {
					task.end()
					writer.WriteHeader(http.StatusOK)
				}
			})
			if tc.status == http.StatusForbidden {
				// The test client connects over loopback, so the source guard rejects it.
				handler = daemon.Handler()
			}
			if tc.status == http.StatusGone {
				daemon.gate.drain()
				handler = http.HandlerFunc(daemon.handleTask)
			}
			srv := httptest.NewServer(handler)
			defer srv.Close()
			conn, err := net.DialTimeout("tcp", srv.Listener.Addr().String(), 5*time.Second)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			if err := conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
				t.Fatal(err)
			}
			body := "--" + boundary + "\r\nContent-Disposition: form-data; name=\"spec\"\r\n\r\n" + tc.body
			// Leave the chunked stream open: the server must not wait for more bytes.
			if _, err := fmt.Fprintf(conn, "POST /tasks HTTP/1.1\r\nHost: localhost\r\nContent-Type: multipart/form-data; boundary=%s\r\nTransfer-Encoding: chunked\r\n\r\n%x\r\n%s\r\n", boundary, len(body), body); err != nil {
				t.Fatal(err)
			}
			reader := bufio.NewReader(conn)
			resp, err := http.ReadResponse(reader, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != tc.status || !resp.Close {
				t.Fatalf("status = %d, close = %v; want %d and close", resp.StatusCode, resp.Close, tc.status)
			}
			if _, err := io.Copy(io.Discard, resp.Body); err != nil {
				t.Fatal(err)
			}
			if _, err := reader.ReadByte(); err != io.EOF {
				t.Fatalf("waiting for connection to close: got %v, want EOF", err)
			}
		})
	}
}

type failRead struct{ t *testing.T }

func (r failRead) Read([]byte) (int, error) {
	r.t.Fatal("read past spec")
	return 0, io.EOF
}
