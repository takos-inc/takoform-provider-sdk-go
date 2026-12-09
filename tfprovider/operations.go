package tfprovider

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/takos-inc/takoform-provider-sdk-go/hostv1"
)

const (
	defaultOperationTimeout     = 5 * time.Minute
	maxOperationWait            = 10 * time.Minute
	maxTransientPollErrors      = 5
	maxPollRetryAfter           = 30 * time.Second
	defaultUncertainReplayDelay = 25 * time.Millisecond
	maxUncertainReplayDelay     = 10 * time.Second
)

func (d *providerData) findAttemptedCreate(ctx context.Context, reference string) (*hostv1.Operation, error) {
	operations, err := collectPages(ctx, func(page hostv1.PageOptions) (hostv1.Page[hostv1.Operation], error) {
		return d.client.ListOperations(ctx, hostv1.OperationFilters{ClientReference: &reference}, page)
	})
	if err != nil {
		return nil, err
	}
	var found *hostv1.Operation
	for _, op := range operations {
		if op.Action != "create" || op.Generation != 1 {
			continue
		}
		if op.ClientReference != nil && *op.ClientReference != reference {
			return nil, errors.New("the Host returned a create Operation with a different client_reference")
		}
		if found != nil {
			return nil, errors.New("the client_reference matches multiple create Operations; inspect those Operations or import the intended UID")
		}
		match := op
		found = &match
	}
	return found, nil
}

// isUncertainMutationError reports whether an idempotent mutation failure leaves
// the Host outcome uncertain and warrants a bounded replay with the exact same
// Idempotency-Key (and Expected-Generation, where applicable).
func isUncertainMutationError(ctx context.Context, err error) bool {
	if err == nil || ctx.Err() != nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	if hostv1.IsRetriesExhausted(err) {
		return false
	}
	var problem *hostv1.ProblemError
	if errors.As(err, &problem) {
		return problem.StatusCode >= 500 && problem.StatusCode <= 599
	}
	if hostv1.IsTransportError(err) {
		return !hostv1.IsTLSOrCertError(err)
	}
	return false
}

func (d *providerData) effectiveMaxReplayDelay() time.Duration {
	if d != nil && d.client != nil {
		return min(maxUncertainReplayDelay, d.client.MaxRetryAfter())
	}
	return maxUncertainReplayDelay
}

func (d *providerData) effectiveMaxPollRetryAfter() time.Duration {
	if d != nil && d.client != nil {
		return min(maxPollRetryAfter, d.client.MaxRetryAfter())
	}
	return maxPollRetryAfter
}

func waitBeforeUncertainReplay(ctx context.Context, cause error, maxDelay time.Duration) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	delay := defaultUncertainReplayDelay
	var problem *hostv1.ProblemError
	if errors.As(cause, &problem) && problem.HasRetryAfter {
		if problem.RetryAfter > maxDelay {
			return false, cause
		}
		if deadline, ok := ctx.Deadline(); ok && problem.RetryAfter > time.Until(deadline) {
			return false, cause
		}
		delay = max(0, problem.RetryAfter)
	}
	if delay > 0 {
		timer := time.NewTimer(delay)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-timer.C:
		}
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	return true, nil
}

func (d *providerData) replayUncertainCreate(ctx context.Context, intent hostv1.CreateResourceRequest, cause error) (hostv1.Operation, error) {
	if hostv1.IsRetriesExhausted(cause) || hostv1.IsTLSOrCertError(cause) {
		return hostv1.Operation{}, cause
	}
	if ok, err := waitBeforeUncertainReplay(ctx, cause, d.effectiveMaxReplayDelay()); !ok {
		return hostv1.Operation{}, err
	}
	return d.client.CreateResource(ctx, intent)
}

func (d *providerData) replayUncertainUpdate(ctx context.Context, uid string, req hostv1.UpdateResourceRequest, cause error) (*hostv1.Operation, bool, error) {
	if ok, err := waitBeforeUncertainReplay(ctx, cause, d.effectiveMaxReplayDelay()); !ok {
		return nil, false, err
	}
	return d.client.UpdateResource(ctx, uid, req)
}

func (d *providerData) replayUncertainUpdateBilling(ctx context.Context, uid string, req hostv1.UpdateResourceBillingRequest, cause error) (hostv1.Resource, error) {
	if ok, err := waitBeforeUncertainReplay(ctx, cause, d.effectiveMaxReplayDelay()); !ok {
		return hostv1.Resource{}, err
	}
	return d.client.UpdateResourceBilling(ctx, uid, req)
}

func (d *providerData) replayUncertainDelete(ctx context.Context, uid string, req hostv1.DeleteResourceRequest, cause error) (hostv1.Operation, error) {
	if ok, err := waitBeforeUncertainReplay(ctx, cause, d.effectiveMaxReplayDelay()); !ok {
		return hostv1.Operation{}, err
	}
	return d.client.DeleteResource(ctx, uid, req)
}

// isDeleteAlreadyDeleted reports whether a DELETE (or post-wait GET) response
// represents a genuine Host-authored not-found or gone problem. Raw untyped
// proxy/CDN HTML or plaintext 404/410 responses (problem.Type == "") are never
// treated as already-deleted to avoid dropping live resources from state.
func isDeleteAlreadyDeleted(err error, replayed bool) bool {
	if hostv1.IsNotFound(err) {
		return true
	}
	var problem *hostv1.ProblemError
	if !errors.As(err, &problem) || problem.Type == "" {
		return false
	}
	if problem.StatusCode == http.StatusGone {
		return problem.Type == hostv1.ProblemNotFound || problem.Type == "about:blank"
	}
	if replayed && problem.StatusCode == http.StatusNotFound {
		return problem.Type == hostv1.ProblemNotFound || problem.Type == "about:blank"
	}
	return false
}

func operationTimeout(discovery hostv1.Discovery) time.Duration {
	if seconds := discovery.Limits.OperationTimeoutSeconds; seconds > 0 {
		return time.Duration(min(seconds, int64(maxOperationWait/time.Second))) * time.Second
	}
	return defaultOperationTimeout
}

func isTransientOperationPollError(ctx context.Context, err error, maxRetryAfter time.Duration) (retryAfter time.Duration, rateOrUnavailable bool, transient bool) {
	if err == nil || ctx.Err() != nil {
		return 0, false, false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return 0, false, false
	}
	if hostv1.IsTLSOrCertError(err) || hostv1.IsRetriesExhausted(err) {
		return 0, false, false
	}
	var problem *hostv1.ProblemError
	if errors.As(err, &problem) {
		if problem.HasRetryAfter {
			if problem.RetryAfter > maxRetryAfter {
				return 0, false, false
			}
			if deadline, ok := ctx.Deadline(); ok && problem.RetryAfter > time.Until(deadline) {
				return 0, false, false
			}
		}
		if hostv1.IsTemporarilyUnavailable(err) || hostv1.IsRateLimited(err) {
			return max(0, problem.RetryAfter), true, true
		}
		if problem.StatusCode == http.StatusBadGateway || problem.StatusCode == http.StatusGatewayTimeout {
			return max(0, problem.RetryAfter), false, true
		}
		return 0, false, false
	}
	if hostv1.IsRetryableTransportError(ctx, err) {
		return 0, false, true
	}
	return 0, false, false
}

func (d *providerData) waitForOperation(ctx context.Context, initial hostv1.Operation) (hostv1.Operation, error) {
	ctx, cancel := context.WithTimeout(ctx, operationTimeout(d.discovery))
	defer cancel()

	maxRetryAfter := d.effectiveMaxPollRetryAfter()
	op := initial
	backoff := 100 * time.Millisecond
	retryAfter := initial.RetryAfter
	transientErrors := 0
	for op.Status == "pending" {
		delay := retryAfter
		if delay <= 0 {
			delay = backoff
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return op, fmt.Errorf("Operation %q is still pending: %w", op.ID, ctx.Err())
		case <-timer.C:
		}
		backoff = min(backoff*2, 3*time.Second)
		next, err := d.client.GetOperation(ctx, op.ID)
		if err != nil {
			if delayHint, rateOrUnavailable, transient := isTransientOperationPollError(ctx, err, maxRetryAfter); transient {
				if rateOrUnavailable {
					retryAfter = delayHint
					continue
				}
				transientErrors++
				if transientErrors <= maxTransientPollErrors {
					retryAfter = delayHint
					continue
				}
			}
			return op, fmt.Errorf("reading Operation %q: %w", op.ID, err)
		}
		transientErrors = 0
		if next.ResourceUID != initial.ResourceUID || next.Generation != initial.Generation || next.Action != initial.Action ||
			initial.ClientReference != nil && next.ClientReference != nil && *next.ClientReference != *initial.ClientReference {
			return op, fmt.Errorf("Operation %q changed its mutation identity", op.ID)
		}
		op, retryAfter = next, next.RetryAfter
	}
	return op, nil
}

func (d *providerData) updateResourceBilling(ctx context.Context, uid string, req hostv1.UpdateResourceBillingRequest) (hostv1.Resource, error) {
	if req.IdempotencyKey == "" {
		req.IdempotencyKey = "tf-v1-billing-" + rand.Text()
	}
	record, err := d.client.UpdateResourceBilling(ctx, uid, req)
	if err != nil && isUncertainMutationError(ctx, err) {
		record, err = d.replayUncertainUpdateBilling(ctx, uid, req, err)
	}
	return record, err
}

func (d *providerData) deleteResource(ctx context.Context, uid string, generation int64) (hostv1.Operation, bool, error) {
	req := hostv1.DeleteResourceRequest{
		ExpectedGeneration: generation,
		IdempotencyKey:     "tf-v1-delete-" + rand.Text(),
	}
	op, err := d.client.DeleteResource(ctx, uid, req)
	if err == nil {
		return op, false, nil
	}
	if isDeleteAlreadyDeleted(err, false) {
		return hostv1.Operation{}, true, nil
	}
	if isUncertainMutationError(ctx, err) {
		replayOp, replayErr := d.replayUncertainDelete(ctx, uid, req, err)
		if replayErr == nil {
			return replayOp, false, nil
		}
		if isDeleteAlreadyDeleted(replayErr, true) {
			return hostv1.Operation{}, true, nil
		}
		return hostv1.Operation{}, false, replayErr
	}
	return hostv1.Operation{}, false, err
}

func (d *providerData) updateSpec(ctx context.Context, uid string, generation int64, spec map[string]any, inputs *map[string]string, force bool) (hostv1.Resource, *hostv1.Operation, error) {
	request := hostv1.UpdateResourceRequest{
		ExpectedGeneration: generation,
		IdempotencyKey:     "tf-v1-update-" + rand.Text(),
		Spec:               spec,
		PrivateInputs:      inputs,
	}
	if force {
		request.Force = &force
	}
	op, changed, err := d.client.UpdateResource(ctx, uid, request)
	if err != nil && isUncertainMutationError(ctx, err) {
		op, changed, err = d.replayUncertainUpdate(ctx, uid, request, err)
	}
	if err != nil {
		return hostv1.Resource{}, nil, err
	}
	if !changed {
		record, err := d.client.GetResource(ctx, uid, false)
		if err == nil && record.Generation != generation {
			err = fmt.Errorf("Resource generation changed from %d to %d during a no-op update", generation, record.Generation)
		}
		if err == nil && inputs != nil {
			err = errors.New("the Host returned a no-op without confirming the private input update")
		}
		return record, nil, err
	}
	terminal, waitErr := d.waitForOperation(ctx, *op)
	record, err := d.client.GetResource(ctx, uid, false)
	if waitErr != nil {
		return record, &terminal, waitErr
	}
	if err == nil && terminal.Status == "succeeded" && record.Generation != terminal.Generation {
		err = fmt.Errorf("Resource generation %d differs from completed Operation generation %d", record.Generation, terminal.Generation)
	}
	return record, &terminal, err
}

func recordFailedOperationMetadata(ctx context.Context, state *tfsdk.State, op hostv1.Operation, diags *diag.Diagnostics) {
	diags.Append(state.SetAttribute(ctx, path.Root("generation"), types.Int64Value(op.Generation))...)
	diags.Append(state.SetAttribute(ctx, path.Root("phase"), types.StringValue("error"))...)
	diags.Append(state.SetAttribute(ctx, path.Root("last_operation"), types.StringValue(op.ID))...)
}

func recordOperationFailure(ctx context.Context, state *tfsdk.State, op hostv1.Operation, secrets map[string]string, diags *diag.Diagnostics) {
	code := "operation_failed"
	message := "operation failed without error details"
	if op.Error != nil {
		code = op.Error.Code
		message = redactSecretValues(op.Error.Message, secrets)
	}
	diags.AddError("Takoform Operation failed", fmt.Sprintf("Operation %q failed (code %s, effect %s): %s", op.ID, code, op.Effect, message))
	if state != nil {
		diags.Append(state.SetAttribute(ctx, path.Root("last_error_code"), types.StringValue(code))...)
		diags.Append(state.SetAttribute(ctx, path.Root("last_error_message"), types.StringValue(message))...)
	}
}
