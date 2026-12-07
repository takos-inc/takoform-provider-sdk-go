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

func (d *providerData) replayUncertainCreate(ctx context.Context, intent hostv1.CreateResourceRequest, cause error) (hostv1.Operation, error) {
	const (
		defaultReplayDelay = 25 * time.Millisecond
		maxReplayDelay     = 10 * time.Second
	)
	delay := defaultReplayDelay
	var problem *hostv1.ProblemError
	if errors.As(cause, &problem) && problem.HasRetryAfter {
		if problem.RetryAfter > maxReplayDelay {
			return hostv1.Operation{}, cause
		}
		delay = problem.RetryAfter
	}
	if delay > 0 {
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return hostv1.Operation{}, ctx.Err()
		case <-timer.C:
		}
	} else if err := ctx.Err(); err != nil {
		return hostv1.Operation{}, err
	}
	return d.client.CreateResource(ctx, intent)
}

func isTransientOperationPollError(ctx context.Context, err error) (retryAfter time.Duration, rateOrUnavailable bool, transient bool) {
	if err == nil || ctx.Err() != nil {
		return 0, false, false
	}
	var problem *hostv1.ProblemError
	if errors.As(err, &problem) {
		if hostv1.IsTemporarilyUnavailable(err) || hostv1.IsRateLimited(err) {
			return problem.RetryAfter, true, true
		}
		if problem.StatusCode == http.StatusBadGateway || problem.StatusCode == http.StatusGatewayTimeout {
			return problem.RetryAfter, false, true
		}
		return 0, false, false
	}
	if hostv1.IsTransportError(err) {
		return 0, false, true
	}
	return 0, false, false
}

func (d *providerData) waitForOperation(ctx context.Context, initial hostv1.Operation) (hostv1.Operation, error) {
	const (
		maxWait                = 10 * time.Minute
		maxTransientPollErrors = 5
	)
	timeout := 2 * time.Minute
	if seconds := d.discovery.Limits.OperationTimeoutSeconds; seconds > 0 {
		timeout = time.Duration(min(seconds, int64(maxWait/time.Second))) * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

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
			if delayHint, rateOrUnavailable, transient := isTransientOperationPollError(ctx, err); transient {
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
