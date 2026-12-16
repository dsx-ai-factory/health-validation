// SPDX-FileCopyrightText: Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Package verdictserver serves host-supplied node verdicts over HTTP and gRPC.
package verdictserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/soheilhy/cmux"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	healthgrpc "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/reflection"
	"google.golang.org/grpc/stats"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/encoding/protowire"

	healthv1 "github.com/dsx-ai-factory/health-validation/proto/go/health/v1"
	"github.com/dsx-ai-factory/health-validation/proto/verdictjson"
)

const (
	defaultMaxInFlightRequests = 32
	httpReadHeaderTimeout      = 10 * time.Second
	httpReadTimeout            = 30 * time.Second
	httpWriteTimeout           = 2 * time.Minute
	httpIdleTimeout            = 2 * time.Minute
	// Keep useful diagnostics while bounding escaped JSON to less than 32 KiB.
	maxDecodeErrorBytes = 4 << 10
)

// Handler evaluates a request. Every produced verdict is a successful response,
// including a verdict whose overall severity is CRITICAL or UNKNOWN.
type Handler func(context.Context, *healthv1.EvaluateRequest) (*healthv1.NodeVerdict, error)

// AfterResponse runs after a verdict has been written successfully. It must
// bound its own work; the request context may already have been canceled.
type AfterResponse func(context.Context, *healthv1.EvaluateRequest, *healthv1.NodeVerdict)

type verdictOptions struct {
	afterResponse       AfterResponse
	liveness            LivenessFunc
	shutdownTimeout     time.Duration
	maxInFlightRequests int
}

type Option func(*verdictOptions)

func WithAfterResponse(callback AfterResponse) Option {
	return func(options *verdictOptions) { options.afterResponse = callback }
}

// WithMaxInFlightRequests bounds admitted requests across HTTP and gRPC.
// Capacity includes request decoding (HTTP), evaluation, delivery, and telemetry.
func WithMaxInFlightRequests(limit int) Option {
	return func(options *verdictOptions) { options.maxInFlightRequests = limit }
}

// WithShutdownTimeout bounds the time allowed for requests to finish at shutdown.
func WithShutdownTimeout(timeout time.Duration) Option {
	return func(options *verdictOptions) {
		if timeout > 0 {
			options.shutdownTimeout = timeout
		}
	}
}

// ServeContext serves plaintext gRPC and HTTP verdict requests on one address.
func ServeContext(ctx context.Context, address string, handler Handler, options ...Option) error {
	listener, err := net.Listen("tcp", address)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", address, err)
	}
	return ServeListener(ctx, listener, handler, options...)
}

// ServeListener takes ownership of listener and closes it before returning.
func ServeListener(ctx context.Context, listener net.Listener, handler Handler, options ...Option) error {
	defer listener.Close()
	if handler == nil {
		return errors.New("verdict handler is required")
	}
	settings := verdictOptions{shutdownTimeout: 5 * time.Second, maxInFlightRequests: defaultMaxInFlightRequests}
	for _, option := range options {
		option(&settings)
	}
	if settings.maxInFlightRequests <= 0 {
		return errors.New("maximum in-flight requests must be positive")
	}
	limit := make(requestLimit, settings.maxInFlightRequests)
	service := &verdictService{handler: handler}
	multiplexer := cmux.New(listener)
	multiplexer.SetReadTimeout(httpReadHeaderTimeout)
	grpcListener := multiplexer.MatchWithWriters(matchGRPCWithWriteDeadline)
	httpListener := multiplexer.Match(cmux.HTTP1Fast())
	grpcServer := grpc.NewServer(grpc.StatsHandler(&responseStats{after: settings.afterResponse}), grpc.UnaryInterceptor(limit.intercept))
	healthv1.RegisterVerdictServiceServer(grpcServer, service)
	// Reflection lets a client read the verdict schema from the server it talks
	// to, so it does not need a copy of verdict.proto that can drift. It is a
	// stream, so it bypasses the unary verdict limiter above.
	reflection.Register(grpcServer)
	var root http.Handler = limit.httpHandler(verdictHTTPHandler(service, settings.afterResponse))
	if settings.liveness != nil {
		healthgrpc.RegisterHealthServer(grpcServer, &healthService{check: settings.liveness, period: livenessWatchPeriod})
		// Probes must not share the verdict limiter or they fail under load.
		routes := http.NewServeMux()
		routes.Handle(healthzPath, healthzHandler(settings.liveness))
		routes.Handle("/", root)
		root = routes
	}
	httpServer := &http.Server{
		Handler:           root,
		ReadHeaderTimeout: httpReadHeaderTimeout,
		ReadTimeout:       httpReadTimeout,
		// Start the write deadline after evaluation so collection has its full budget.
		WriteTimeout: 0,
		IdleTimeout:  httpIdleTimeout,
	}
	serveErrors := make(chan error, 3)
	go func() { serveErrors <- grpcServer.Serve(grpcListener) }()
	go func() { serveErrors <- httpServer.Serve(httpListener) }()
	go func() { serveErrors <- multiplexer.Serve() }()

	var firstErr error
	consumed := 0
	select {
	case <-ctx.Done():
	case firstErr = <-serveErrors:
		consumed++
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), settings.shutdownTimeout)
	defer cancel()
	grpcStopped := make(chan struct{})
	go func() { grpcServer.GracefulStop(); close(grpcStopped) }()
	httpStopped := make(chan struct{})
	go func() {
		if err := httpServer.Shutdown(shutdownCtx); err != nil {
			slog.Warn("HTTP graceful shutdown failed; closing active connections", "error", err)
			_ = httpServer.Close()
		}
		close(httpStopped)
	}()
	select {
	case <-grpcStopped:
	case <-shutdownCtx.Done():
		// GracefulStop may still be waiting for a handler that ignores its
		// context. Stop must not make the shutdown deadline unbounded.
		go grpcServer.Stop()
	}
	select {
	case <-httpStopped:
	case <-shutdownCtx.Done():
		_ = httpServer.Close()
		<-httpStopped
	}
	// cmux may still be blocked accepting a new connection after both child
	// servers stopped, so close its listener before draining their results.
	_ = listener.Close()
drain:
	for consumed < 3 {
		select {
		case <-serveErrors:
			consumed++
		case <-shutdownCtx.Done():
			_ = httpServer.Close()
			break drain
		}
	}
	if ctx.Err() != nil || errors.Is(firstErr, net.ErrClosed) || errors.Is(firstErr, http.ErrServerClosed) || errors.Is(firstErr, grpc.ErrServerStopped) {
		return nil
	}
	return firstErr
}

type requestLimit chan struct{}

func (limit requestLimit) acquire() bool {
	select {
	case limit <- struct{}{}:
		return true
	default:
		return false
	}
}

func (limit requestLimit) httpHandler(next http.Handler) http.Handler {
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if !limit.acquire() {
			_ = http.NewResponseController(writer).SetWriteDeadline(time.Now().Add(httpWriteTimeout))
			writeHTTPError(writer, status.Error(codes.ResourceExhausted, "too many in-flight verdict requests"))
			return
		}
		defer func() { <-limit }()
		next.ServeHTTP(writer, request)
	})
}

func (limit requestLimit) intercept(ctx context.Context, request any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
	if info != nil && info.FullMethod == healthCheckMethod {
		return handler(ctx, request)
	}
	response, ok := ctx.Value(responseKey{}).(*responseState)
	if !ok {
		return nil, status.Error(codes.Internal, "missing RPC response state")
	}
	if !limit.acquire() {
		return nil, status.Error(codes.ResourceExhausted, "too many in-flight verdict requests")
	}
	// stats.End runs after delivery, including cancellation and transport errors.
	response.release = func() { <-limit }
	return handler(ctx, request)
}

// Classification writes SETTINGS before gRPC owns the connection and its deadlines.
func matchGRPCWithWriteDeadline(writer io.Writer, reader io.Reader) bool {
	connection, ok := writer.(net.Conn)
	if !ok {
		return false
	}
	if err := connection.SetWriteDeadline(time.Now().Add(httpReadHeaderTimeout)); err != nil {
		return false
	}
	matched := cmux.HTTP2MatchHeaderFieldPrefixSendSettings("content-type", "application/grpc")(writer, reader)
	if err := connection.SetWriteDeadline(time.Time{}); err != nil {
		return false
	}
	return matched
}

type verdictService struct {
	healthv1.UnimplementedVerdictServiceServer
	handler Handler
}

func (service *verdictService) Evaluate(ctx context.Context, request *healthv1.EvaluateRequest) (*healthv1.NodeVerdict, error) {
	if request == nil {
		return nil, status.Error(codes.InvalidArgument, "request is required")
	}
	if err := rejectRemovedFields(request); err != nil {
		return nil, err
	}
	verdict, err := service.handler(ctx, request)
	if err != nil {
		return nil, transportError(err)
	}
	if verdict == nil {
		return nil, status.Error(codes.Internal, "evaluation produced no verdict")
	}
	if response, ok := ctx.Value(responseKey{}).(*responseState); ok {
		response.request, response.verdict = request, verdict
	}
	return verdict, nil
}

// rejectRemovedFields fails a client built before xid_from and xid_to became
// timestamps. Protobuf would otherwise ignore its bounds and evaluate the
// default window.
func rejectRemovedFields(request *healthv1.EvaluateRequest) error {
	for unknown := request.ProtoReflect().GetUnknown(); len(unknown) > 0; {
		number, _, size := protowire.ConsumeField(unknown)
		if size < 0 {
			return status.Error(codes.InvalidArgument, "malformed evaluate request")
		}
		if number == 4 || number == 5 {
			return status.Errorf(codes.InvalidArgument,
				"field %d is removed: xid_from and xid_to are now google.protobuf.Timestamp fields 6 and 7; regenerate the client from verdict.proto", number)
		}
		unknown = unknown[size:]
	}
	return nil
}

func transportError(err error) error {
	if errors.Is(err, context.Canceled) {
		return status.Error(codes.Canceled, "request canceled")
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return status.Error(codes.DeadlineExceeded, "request deadline exceeded")
	}
	if _, ok := status.FromError(err); ok {
		return err
	}
	return status.Error(codes.Internal, err.Error())
}

type (
	responseKey   struct{}
	responseState struct {
		release func()
		request *healthv1.EvaluateRequest
		verdict *healthv1.NodeVerdict
	}
)
type responseStats struct{ after AfterResponse }

func (handler *responseStats) TagRPC(ctx context.Context, _ *stats.RPCTagInfo) context.Context {
	return context.WithValue(ctx, responseKey{}, &responseState{})
}

func (handler *responseStats) HandleRPC(ctx context.Context, event stats.RPCStats) {
	end, ok := event.(*stats.End)
	if !ok {
		return
	}
	response, ok := ctx.Value(responseKey{}).(*responseState)
	if !ok {
		return
	}
	if response.release != nil {
		defer response.release()
	}
	if end.Error == nil && handler.after != nil && response.verdict != nil {
		handler.after(ctx, response.request, response.verdict)
	}
}

func (*responseStats) TagConn(ctx context.Context, _ *stats.ConnTagInfo) context.Context { return ctx }
func (*responseStats) HandleConn(context.Context, stats.ConnStats)                       {}

func verdictHTTPHandler(service *verdictService, after AfterResponse) http.Handler {
	mux := http.NewServeMux()
	evaluate := func(writer http.ResponseWriter, request *http.Request) {
		if request.Method != http.MethodGet && request.Method != http.MethodPost {
			writer.Header().Set("Allow", "GET, POST")
			http.Error(writer, "only GET and POST are supported", http.StatusMethodNotAllowed)
			return
		}
		input, err := decodeEvaluateRequest(writer, request)
		if err != nil {
			_ = http.NewResponseController(writer).SetWriteDeadline(time.Now().Add(httpWriteTimeout))
			writeHTTPError(writer, err)
			return
		}
		verdict, err := service.Evaluate(request.Context(), input)
		_ = http.NewResponseController(writer).SetWriteDeadline(time.Now().Add(httpWriteTimeout))
		if err != nil {
			writeHTTPError(writer, err)
			return
		}
		out, err := marshalVerdict(verdict)
		if err != nil {
			writeHTTPError(writer, status.Error(codes.Internal, "encode verdict"))
			return
		}
		writer.Header().Set("Content-Type", "application/json")
		writer.Header().Set("Content-Length", strconv.Itoa(len(out)))
		if _, writeErr := writer.Write(out); writeErr != nil {
			return
		}
		// Flush before telemetry; otherwise net/http can buffer the response
		// until the metrics export finishes.
		if flushErr := http.NewResponseController(writer).Flush(); flushErr != nil {
			return
		}
		if after != nil {
			after(request.Context(), input, verdict)
		}
	}
	mux.HandleFunc("/verdict", evaluate)
	return mux
}

func decodeEvaluateRequest(writer http.ResponseWriter, request *http.Request) (*healthv1.EvaluateRequest, error) {
	input := &healthv1.EvaluateRequest{}
	var body []byte
	if request.Method == http.MethodGet {
		values, err := urlQuery(request)
		if err != nil {
			return nil, invalidRequestError(err.Error())
		}
		body, err = json.Marshal(values)
		if err != nil {
			return nil, status.Error(codes.InvalidArgument, "invalid query")
		}
	} else {
		if request.URL.RawQuery != "" {
			return nil, status.Error(codes.InvalidArgument, "POST overrides belong in the request body")
		}
		var err error
		body, err = io.ReadAll(http.MaxBytesReader(writer, request.Body, 1<<20))
		if err != nil {
			return nil, status.Error(codes.InvalidArgument, "request body exceeds 1 MiB or could not be read")
		}
		if len(strings.TrimSpace(string(body))) == 0 {
			body = []byte("{}")
		}
	}
	if err := (protojson.UnmarshalOptions{}).Unmarshal(body, input); err != nil {
		return nil, invalidRequestError("invalid evaluation request: " + err.Error())
	}
	return input, nil
}

func invalidRequestError(message string) error {
	// Bound diagnostics before JSON escaping, which can expand each byte sixfold.
	if len(message) > maxDecodeErrorBytes {
		message = strings.ToValidUTF8(message[:maxDecodeErrorBytes-3], "?") + "..."
	}
	return status.Error(codes.InvalidArgument, message)
}

func urlQuery(request *http.Request) (map[string]any, error) {
	query, err := url.ParseQuery(request.URL.RawQuery)
	if err != nil {
		return nil, fmt.Errorf("invalid request query: %w", err)
	}
	values := make(map[string]any, len(query))
	for name, entries := range query {
		if len(entries) != 1 {
			return nil, fmt.Errorf("request parameter %q must occur once", name)
		}
		switch name {
		case "cadence", "execution_context", "node_id", "xid_from", "xid_to", "xid_cursor":
			values[name] = entries[0]
		case "include_active":
			switch entries[0] {
			case "true":
				values[name] = true
			case "false":
				values[name] = false
			default:
				return nil, fmt.Errorf("request parameter %q must be true or false", name)
			}
		default:
			return nil, fmt.Errorf("unknown request parameter %q", name)
		}
	}
	return values, err
}

func marshalVerdict(verdict *healthv1.NodeVerdict) ([]byte, error) {
	return verdictjson.Marshal(verdict)
}

func writeHTTPError(writer http.ResponseWriter, err error) {
	code := http.StatusInternalServerError
	switch status.Code(err) {
	case codes.InvalidArgument:
		code = http.StatusBadRequest
	case codes.Canceled:
		code = http.StatusRequestTimeout
	case codes.DeadlineExceeded:
		code = http.StatusGatewayTimeout
	case codes.Unavailable:
		code = http.StatusServiceUnavailable
	case codes.ResourceExhausted:
		code = http.StatusTooManyRequests
	}
	writer.Header().Set("Content-Type", "application/json")
	writer.WriteHeader(code)
	_ = json.NewEncoder(writer).Encode(map[string]string{"error": status.Convert(err).Message()})
}
