package mcp

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/sheathedsharp/option-berth/engine/internal/berth"
	"github.com/sheathedsharp/option-berth/engine/internal/kernel"
)

// CodedError carries a stable machine code + actionable hint for MCP callers.
type CodedError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Hint    string `json:"hint,omitempty"`
}

func (e *CodedError) Error() string { return e.Message }

// ClassifyError converts arbitrary Go errors into compact CodedErrors.
func ClassifyError(err error) CodedError {
	if err == nil {
		return CodedError{}
	}
	var ce *CodedError
	if errors.As(err, &ce) {
		return *ce
	}
	return CodedError{
		Code:    "runtime_error",
		Message: strings.TrimSpace(err.Error()),
	}
}

// Backend executes the 3 v5 Berth transactional primitives.
type Backend interface {
	Sense(ctx context.Context, req berth.SenseRequest) (berth.BerthState, error)
	SenseAll(ctx context.Context, baseDir string) (berth.SenseAllResult, error)
	Apply(ctx context.Context, req berth.ApplyRequest) (berth.ActionReceipt, error)
	Verify(ctx context.Context, req berth.VerifyRequest) (berth.VerifyReceipt, error)
}

// KernelBackend routes through the single-writer Berth Kernel when running (or
// auto-started on Apply outside sandboxes), and falls back transparently to
// direct in-process berth execution when BERTH_NO_KERNEL=1 or inside sandboxes.
type KernelBackend struct {
	client *kernel.Client
}

// NewKernelBackend creates the default production MCP backend.
func NewKernelBackend(socketPath string) *KernelBackend {
	return &KernelBackend{client: kernel.NewClient(socketPath)}
}

func (b *KernelBackend) Sense(ctx context.Context, req berth.SenseRequest) (berth.BerthState, error) {
	if b.client != nil {
		pCtx, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
		h, err := b.client.Health(pCtx)
		cancel()
		if err == nil && h.OK {
			if st, kErr := b.client.Sense(ctx, req); kErr == nil {
				return st, nil
			}
		}
	}
	return berth.Sense(ctx, req)
}

func (b *KernelBackend) SenseAll(ctx context.Context, baseDir string) (berth.SenseAllResult, error) {
	if b.client != nil {
		pCtx, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
		h, err := b.client.Health(pCtx)
		cancel()
		if err == nil && h.OK {
			if res, kErr := b.client.SenseAll(ctx, baseDir, h.ProxyPort); kErr == nil {
				return res, nil
			}
		}
	}
	return berth.SenseAll(ctx, baseDir, 0)
}

func (b *KernelBackend) Apply(ctx context.Context, req berth.ApplyRequest) (berth.ActionReceipt, error) {
	if b.client != nil && !kernel.AutoStartDisabled() {
		if req.Action != berth.ActionDown {
			if h, err := b.client.EnsureRunning(ctx); err == nil && h.OK {
				return b.client.Apply(ctx, req)
			}
		} else {
			pCtx, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
			h, err := b.client.Health(pCtx)
			cancel()
			if err == nil && h.OK {
				return b.client.Apply(ctx, req)
			}
		}
	}
	return berth.Apply(ctx, req)
}

func (b *KernelBackend) Verify(ctx context.Context, req berth.VerifyRequest) (berth.VerifyReceipt, error) {
	if b.client != nil {
		pCtx, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
		h, err := b.client.Health(pCtx)
		cancel()
		if err == nil && h.OK {
			if res, kErr := b.client.Verify(ctx, req); kErr == nil {
				return res, nil
			}
		}
	}
	return berth.Verify(ctx, req)
}
