package docker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"syscall"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
)

const (
	dockerConnectTimeout = 5 * time.Second
	dockerReadTimeout    = 10 * time.Second
	dockerReadRetryDelay = 200 * time.Millisecond
)

// Moby's implicit first ping holds a mutex that other callers cannot stop
// waiting on when their own contexts expire. Negotiate explicitly instead.
// One caller takes the token, returns it on failure, or closes the channel
// on success so all subsequent requests go straight through.
func newAPINegotiation() chan struct{} {
	if strings.TrimPrefix(strings.TrimSpace(os.Getenv(client.EnvOverrideAPIVersion)), "v") != "" {
		return nil // client.FromEnv already selected a fixed API version.
	}
	token := make(chan struct{}, 1)
	token <- struct{}{}
	return token
}

func (m *Monitor) negotiateDockerAPI(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if m.apiNegotiation == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, dockerConnectTimeout)
	defer cancel()
	select {
	case <-ctx.Done():
		return fmt.Errorf("等待 Docker API 版本协商失败: %w", ctx.Err())
	case _, ok := <-m.apiNegotiation:
		if !ok {
			return nil
		}
	}
	_, err := m.cli.Ping(ctx, client.PingOptions{NegotiateAPIVersion: true})
	if err != nil {
		m.apiNegotiation <- struct{}{}
		return fmt.Errorf("协商 Docker API 版本失败: %w", err)
	}
	close(m.apiNegotiation)
	return nil
}

// An inspect can run under the inventory lock or on the serial operation
// worker. Bound both, and respect any shorter deadline on the whole snapshot.
func (m *Monitor) inspectContainer(ctx context.Context, id string) (container.InspectResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, dockerReadTimeout)
	defer cancel()
	if err := m.negotiateDockerAPI(ctx); err != nil {
		return container.InspectResponse{}, err
	}
	inspect, err := m.cli.ContainerInspect(ctx, id, client.ContainerInspectOptions{})
	return inspect.Container, err
}

// At most two read-only snapshots share one deadline. A slow first read
// keeps its full budget even when the second one starts. The first success
// cancels the other read. Never repeat the dashboard action itself.
func (m *Monitor) readLiveSnapshot(ctx context.Context) ([]*ContainerState, error) {
	ctx, cancel := context.WithTimeout(ctx, dockerReadTimeout)
	defer cancel()
	type result struct {
		states []*ContainerState
		err    error
	}
	results := make(chan result, 2)
	read := func() {
		select {
		case <-m.stopCh:
			return
		default:
		}
		states, err := m.listContainerStates(ctx)
		results <- result{states, err}
	}
	go read()
	retry := time.After(dockerReadTimeout / 2)
	var firstErr error
	for {
		select {
		case <-m.stopCh:
			return nil, context.Canceled
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-retry:
			retry = nil
			if firstErr == nil {
				slog.Warn("读取 Docker 容器列表较慢，正在补发一次查询", "duration", dockerReadTimeout/2)
			}
			go read()
		case r := <-results:
			if r.err == nil {
				if firstErr != nil {
					slog.Warn("读取 Docker 容器列表失败，重试后恢复", "error", firstErr)
				}
				return r.states, nil
			}
			if firstErr != nil {
				// The HTTP handler logs the failure and deduplicates polling errors.
				return nil, fmt.Errorf("两次读取均失败（%v）: %w", firstErr, r.err)
			}
			firstErr = r.err
			if retry != nil {
				if !retryableDockerRead(r.err) {
					return nil, r.err
				}
				retry = time.After(dockerReadRetryDelay)
			}
		}
	}
}

func retryableDockerRead(err error) bool {
	return client.IsErrConnectionFailed(err) || cerrdefs.IsDeadlineExceeded(err) ||
		cerrdefs.IsUnavailable(err) || cerrdefs.IsInternal(err) ||
		errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)
}
