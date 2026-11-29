package selectlogging

import (
	"context"
	"io"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/grpc-ecosystem/go-grpc-middleware/v2/interceptors"
	"github.com/grpc-ecosystem/go-grpc-middleware/v2/interceptors/logging"
	"github.com/grpc-ecosystem/go-grpc-middleware/v2/interceptors/selector"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type testClientStream struct {
	grpc.ClientStream
	ctx      context.Context
	receives []error
}

func (s *testClientStream) Context() context.Context { return s.ctx }
func (s *testClientStream) SendMsg(any) error        { return nil }

func (s *testClientStream) open(ctx context.Context, _ *grpc.StreamDesc, _ *grpc.ClientConn, _ string, _ ...grpc.CallOption) (grpc.ClientStream, error) {
	s.ctx = ctx
	return s, nil
}

func (s *testClientStream) RecvMsg(any) error {
	err := s.receives[0]
	s.receives = s.receives[1:]
	return err
}

func TestStreamClientInterceptorFinish(t *testing.T) {
	denied := status.Error(codes.PermissionDenied, "test RPC denied")
	for _, tc := range []struct {
		name        string
		desc        grpc.StreamDesc
		ignore      bool
		receives    []error
		finishAfter int
		finishCode  string
	}{
		{"status error", grpc.StreamDesc{ServerStreams: true}, false, []error{nil, denied, denied}, 2, "PermissionDenied"},
		{"server stream EOF", grpc.StreamDesc{ServerStreams: true}, false, []error{nil, io.EOF, io.EOF}, 2, "OK"},
		{"client stream response", grpc.StreamDesc{ClientStreams: true}, false, []error{nil, io.EOF}, 1, "OK"},
		{"ignored stream", grpc.StreamDesc{ServerStreams: true}, true, []error{nil, denied}, 0, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var finishes []string
			logger := logging.LoggerFunc(func(_ context.Context, _ logging.Level, msg string, fields ...any) {
				if msg != "finished call" {
					return
				}
				finishCode := ""
				for i := 0; i+1 < len(fields); i += 2 {
					if fields[i] == "grpc.code" {
						finishCode, _ = fields[i+1].(string)
						break
					}
				}
				finishes = append(finishes, finishCode)
			})
			matcher := selector.MatchFunc(func(context.Context, interceptors.CallMeta) bool { return !tc.ignore })
			interceptor := StreamClientInterceptor(logger, matcher, WithLogOnEvents(FinishCall))
			fake := &testClientStream{receives: tc.receives}
			stream, err := interceptor(context.Background(), &tc.desc, nil, "/test.Service/Stream", fake.open)
			if err != nil {
				t.Fatal(err)
			}
			if err := stream.SendMsg(nil); err != nil {
				t.Fatal(err)
			}

			for i, wantErr := range tc.receives {
				if gotErr := stream.RecvMsg(nil); gotErr != wantErr {
					t.Fatalf("receive %d returned %v, want %v", i+1, gotErr, wantErr)
				}
				var want []string
				if tc.finishAfter > 0 && i+1 >= tc.finishAfter {
					want = []string{tc.finishCode}
				}
				if !reflect.DeepEqual(finishes, want) {
					t.Fatalf("after receive %d, finish codes = %v, want %v", i+1, finishes, want)
				}
			}
		})
	}
}

func TestStreamClientInterceptorRechecksFilterBeforeFinish(t *testing.T) {
	converting := make(chan struct{})
	release := make(chan struct{})
	resume := sync.OnceFunc(func() { close(release) })
	defer resume()

	var first sync.Once
	var finishes int
	logger := logging.LoggerFunc(func(_ context.Context, _ logging.Level, msg string, _ ...any) {
		if msg == "finished call" {
			finishes++
		}
	})
	matcher := selector.MatchFunc(func(context.Context, interceptors.CallMeta) bool { return false })
	code := WithCodes(func(err error) codes.Code {
		first.Do(func() {
			close(converting)
			<-release
		})
		return status.Code(err)
	})
	interceptor := StreamClientInterceptor(logger, matcher, WithLogOnEvents(FinishCall), code)
	denied := status.Error(codes.PermissionDenied, "test RPC denied")
	fake := &testClientStream{receives: []error{denied}}
	desc := &grpc.StreamDesc{ClientStreams: true, ServerStreams: true}
	stream, err := interceptor(context.Background(), desc, nil, "/test.Service/Bidi", fake.open)
	if err != nil {
		t.Fatal(err)
	}

	received := make(chan error, 1)
	go func() { received <- stream.RecvMsg(nil) }()
	select {
	case <-converting:
	case <-time.After(5 * time.Second):
		t.Fatal("receive did not enter the logging callback")
	}
	err = stream.SendMsg(nil)
	resume()
	if err != nil {
		t.Fatal(err)
	}
	if err := <-received; err != denied {
		t.Fatalf("receive returned %v, want %v", err, denied)
	}
	if finishes != 0 {
		t.Errorf("finish logs after matcher rejected the stream = %d, want 0", finishes)
	}
}

func TestStreamClientInterceptorLogsStartOnceWithConcurrentSendAndReceive(t *testing.T) {
	converting := make(chan struct{}, 2)
	release := make(chan struct{})
	resume := sync.OnceFunc(func() { close(release) })
	defer resume()

	var starts atomic.Int32
	logger := logging.LoggerFunc(func(_ context.Context, _ logging.Level, msg string, _ ...any) {
		if msg == "started call" {
			starts.Add(1)
		}
	})
	matcher := selector.MatchFunc(func(context.Context, interceptors.CallMeta) bool { return true })
	code := WithCodes(func(err error) codes.Code {
		converting <- struct{}{}
		<-release
		return status.Code(err)
	})
	interceptor := StreamClientInterceptor(logger, matcher, WithLogOnEvents(StartCall), code)
	fake := &testClientStream{receives: []error{nil}}
	desc := &grpc.StreamDesc{ClientStreams: true, ServerStreams: true}
	stream, err := interceptor(context.Background(), desc, nil, "/test.Service/Bidi", fake.open)
	if err != nil {
		t.Fatal(err)
	}

	done := make(chan error, 2)
	go func() { done <- stream.SendMsg(nil) }()
	go func() { done <- stream.RecvMsg(nil) }()
	timeout := time.After(5 * time.Second)
	for range 2 {
		select {
		case <-converting:
		case <-timeout:
			t.Fatal("send and receive did not enter the logging callback")
		}
	}
	resume()
	for range 2 {
		if err := <-done; err != nil {
			t.Error(err)
		}
	}
	if got := starts.Load(); got != 1 {
		t.Errorf("start logs = %d, want 1", got)
	}
}
