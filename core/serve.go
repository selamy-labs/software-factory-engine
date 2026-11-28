package core

import (
	"context"
	"errors"
	"net"
	"time"

	"google.golang.org/grpc"

	factoryv1 "github.com/selamy-labs/software-factory-engine/proto/selamy/factory/v1"
)

// Serve runs the gRPC server and controller until cancellation. The caller
// retains ownership of the service and must close it after Serve returns.
func (s *Service) Serve(ctx context.Context, listener net.Listener, interval time.Duration) error {
	address, ok := listener.Addr().(*net.TCPAddr)
	if !ok || !address.IP.IsLoopback() {
		return errors.New("core: listener must use a loopback IP")
	}
	if s.controller == nil || interval <= 0 {
		return errors.New("core: controller and positive interval required")
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	if s.authToken == "" {
		return errors.New("core: local authorization token is required")
	}
	server := grpc.NewServer(grpc.UnaryInterceptor(requireToken(s.authToken)))
	factoryv1.RegisterFactoryServiceServer(server, s)
	results := make(chan error, 2)
	go func() { results <- server.Serve(listener) }()
	go func() { results <- s.Run(ctx, interval) }()
	err := <-results
	cancel()
	server.Stop()
	<-results
	if errors.Is(err, grpc.ErrServerStopped) {
		return nil
	}
	return err
}
