package selectlogging

import (
	"context"
	"io"
	"reflect"
	"testing"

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
			stream, err := interceptor(context.Background(), &tc.desc, nil, "/test.Service/Stream",
				func(ctx context.Context, _ *grpc.StreamDesc, _ *grpc.ClientConn, _ string, _ ...grpc.CallOption) (grpc.ClientStream, error) {
					return &testClientStream{ctx: ctx, receives: tc.receives}, nil
				})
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
