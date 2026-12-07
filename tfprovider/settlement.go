package tfprovider

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/takos-inc/takoform-provider-sdk-go/hostv1"
)

type billingBinding struct {
	id        string
	revision  string
	allowance string
}

type attributeReader interface {
	GetAttribute(context.Context, path.Path, any) diag.Diagnostics
}

func stringAttrValue(ctx context.Context, data attributeReader, name string, diags *diag.Diagnostics) types.String {
	var value types.String
	diags.Append(data.GetAttribute(ctx, path.Root(name), &value)...)
	return value
}

func modifyAllowancePlan(ctx context.Context, data *providerData, formURL string, derived []DerivedOutput, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.State.Raw.IsNull() || !req.State.Raw.IsKnown() || req.Config.Raw.IsNull() || !req.Config.Raw.IsKnown() {
		return
	}

	cfgOfferingID := stringAttrValue(ctx, req.Config, "offering_id", &resp.Diagnostics)
	cfgOfferingRev := stringAttrValue(ctx, req.Config, "offering_revision", &resp.Diagnostics)
	cfgAllowanceID := stringAttrValue(ctx, req.Config, "allowance_id", &resp.Diagnostics)

	priorOfferingID := stringAttrValue(ctx, req.State, "offering_id", &resp.Diagnostics)
	priorOfferingRev := stringAttrValue(ctx, req.State, "offering_revision", &resp.Diagnostics)
	priorAllowanceID := stringAttrValue(ctx, req.State, "allowance_id", &resp.Diagnostics)

	planOfferingID := stringAttrValue(ctx, resp.Plan, "offering_id", &resp.Diagnostics)
	planOfferingRev := stringAttrValue(ctx, resp.Plan, "offering_revision", &resp.Diagnostics)
	planAllowanceID := stringAttrValue(ctx, resp.Plan, "allowance_id", &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}

	if cfgOfferingID.IsNull() && planOfferingID.IsUnknown() && !priorOfferingID.IsUnknown() {
		planOfferingID = priorOfferingID
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("offering_id"), planOfferingID)...)
	}
	sameOffering := !planOfferingID.IsUnknown() && !priorOfferingID.IsUnknown() && planOfferingID.Equal(priorOfferingID)
	if !sameOffering {
		if cfgOfferingRev.IsNull() {
			planOfferingRev = types.StringUnknown()
			resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("offering_revision"), planOfferingRev)...)
		}
		if cfgAllowanceID.IsNull() {
			planAllowanceID = types.StringUnknown()
			resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("allowance_id"), planAllowanceID)...)
		}
		markMutationOutputsUnknown(ctx, resp, derived)
		return
	}
	if cfgOfferingRev.IsNull() && planOfferingRev.IsUnknown() && !priorOfferingRev.IsUnknown() {
		planOfferingRev = priorOfferingRev
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("offering_revision"), planOfferingRev)...)
	}
	sameOfferingRevision := !planOfferingRev.IsUnknown() && !priorOfferingRev.IsUnknown() && planOfferingRev.Equal(priorOfferingRev)
	if !sameOfferingRevision {
		if cfgAllowanceID.IsNull() {
			planAllowanceID = types.StringUnknown()
			resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("allowance_id"), planAllowanceID)...)
		}
		markMutationOutputsUnknown(ctx, resp, derived)
		return
	}
	if resp.Diagnostics.HasError() {
		return
	}
	if !cfgAllowanceID.IsNull() {
		if planAllowanceID.IsUnknown() || !planAllowanceID.Equal(priorAllowanceID) {
			markMutationOutputsUnknown(ctx, resp, derived)
		}
		return
	}

	prior := billingBinding{
		id:        priorOfferingID.ValueString(),
		revision:  priorOfferingRev.ValueString(),
		allowance: priorAllowanceID.ValueString(),
	}
	if data == nil || data.discovery.Settlement == nil || prior.id == "" || prior.revision == "" || prior.allowance == "" {
		if planAllowanceID.IsUnknown() && !priorAllowanceID.IsUnknown() {
			planAllowanceID = priorAllowanceID
			resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("allowance_id"), planAllowanceID)...)
		}
		if planAllowanceID.IsUnknown() || !planAllowanceID.Equal(priorAllowanceID) {
			markMutationOutputsUnknown(ctx, resp, derived)
		}
		return
	}
	offering, err := data.selectOffering(ctx, formURL, prior)
	if err != nil {
		hostError(&resp.Diagnostics, "Cannot check the current Takoform Offering for allowance removal", err)
		return
	}
	if offering.Pricing == "free" {
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("allowance_id"), types.StringNull())...)
		markMutationOutputsUnknown(ctx, resp, derived)
		return
	}
	if planAllowanceID.IsUnknown() && !priorAllowanceID.IsUnknown() {
		planAllowanceID = priorAllowanceID
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("allowance_id"), planAllowanceID)...)
	}
	if planAllowanceID.IsUnknown() || !planAllowanceID.Equal(priorAllowanceID) {
		markMutationOutputsUnknown(ctx, resp, derived)
	}
}

func readBilling(ctx context.Context, values attributeReader, diags *diag.Diagnostics) billingBinding {
	return billingBinding{
		id:        stringAttrValue(ctx, values, "offering_id", diags).ValueString(),
		revision:  stringAttrValue(ctx, values, "offering_revision", diags).ValueString(),
		allowance: stringAttrValue(ctx, values, "allowance_id", diags).ValueString(),
	}
}

func updateBillingSelection(ctx context.Context, req resource.UpdateRequest, prior billingBinding, diags *diag.Diagnostics) billingBinding {
	next := readBilling(ctx, req.Plan, diags)
	if next.id == "" {
		next.id = prior.id
	}
	sameOffering := next.id == prior.id
	if !req.Config.Raw.IsNull() && req.Config.Raw.IsKnown() {
		configuredRevision := stringAttrValue(ctx, req.Config, "offering_revision", diags)
		if !sameOffering && !configuredRevision.IsUnknown() && configuredRevision.ValueString() == "" {
			next.revision = ""
		}
		configuredAllowance := stringAttrValue(ctx, req.Config, "allowance_id", diags)
		if !configuredAllowance.IsUnknown() {
			next.allowance = configuredAllowance.ValueString()
		}
	}
	if sameOffering && next.revision == "" {
		next.revision = prior.revision
	}
	return next
}

func bindingFromSettlement(s *hostv1.CreateResourceSettlement) billingBinding {
	if s == nil {
		return billingBinding{}
	}
	result := billingBinding{id: s.Offering.ID, revision: s.Offering.Revision}
	if s.AllowanceID != nil {
		result.allowance = *s.AllowanceID
	}
	return result
}

func bindingFromResource(record hostv1.Resource) billingBinding {
	if record.Billing == nil {
		return billingBinding{}
	}
	return bindingFromSettlement(&hostv1.CreateResourceSettlement{
		Offering:    record.Billing.Offering,
		AllowanceID: record.Billing.AllowanceID,
	})
}

func (d *providerData) resolveSettlement(ctx context.Context, formURL string, selection, prior billingBinding) (*hostv1.CreateResourceSettlement, error) {
	if d.discovery.Settlement == nil {
		if selection != (billingBinding{}) {
			return nil, errors.New("the Host does not advertise settlement; remove the resource's billing selection")
		}
		return nil, nil
	}
	if selection.id == "" && selection.revision != "" {
		return nil, errors.New("offering_revision requires offering_id")
	}
	offering, err := d.selectOffering(ctx, formURL, selection)
	if err != nil {
		return nil, err
	}

	settlement := &hostv1.CreateResourceSettlement{
		Offering: hostv1.OfferingRef{ID: offering.ID, Revision: offering.Revision},
	}
	switch offering.Pricing {
	case "free":
		if selection.allowance != "" {
			settlement.AllowanceID = &selection.allowance
		}
	case "metered", "included":
		allowance := selection.allowance
		if allowance == "" && offering.ID == prior.id && offering.Revision == prior.revision {
			allowance = prior.allowance
		}
		if allowance == "" {
			allowance = d.settlementAllowanceID
		}
		if allowance == "" {
			return nil, fmt.Errorf("Offering %q requires an Allowance; set allowance_id or settlement_allowance_id", offering.ID)
		}
		settlement.AllowanceID = &allowance
	default:
		return nil, fmt.Errorf("Offering %q uses unrecognized pricing %q", offering.ID, offering.Pricing)
	}
	return settlement, nil
}

func (d *providerData) getOfferingRevision(ctx context.Context, id, revision string) (hostv1.Offering, error) {
	key := offeringRevisionKey{id: id, revision: revision}
	for {
		d.offeringMu.RLock()
		cached := d.offeringCache[key]
		d.offeringMu.RUnlock()
		if cached != nil {
			return *cached, nil
		}

		d.offeringMu.Lock()
		if cached = d.offeringCache[key]; cached != nil {
			d.offeringMu.Unlock()
			return *cached, nil
		}
		if flight := d.offeringFlights[key]; flight != nil {
			d.offeringMu.Unlock()
			select {
			case <-flight.done:
				if flight.err == nil {
					return flight.offering, nil
				}
				if ctx.Err() == nil && (errors.Is(flight.err, context.Canceled) || errors.Is(flight.err, context.DeadlineExceeded)) {
					continue
				}
				return hostv1.Offering{}, flight.err
			case <-ctx.Done():
				return hostv1.Offering{}, ctx.Err()
			}
		}
		if d.offeringFlights == nil {
			d.offeringFlights = make(map[offeringRevisionKey]*offeringFlight)
		}
		flight := &offeringFlight{done: make(chan struct{})}
		d.offeringFlights[key] = flight
		d.offeringMu.Unlock()

		var (
			offering hostv1.Offering
			err      error
		)
		func() {
			completed := false
			defer func() {
				d.offeringMu.Lock()
				delete(d.offeringFlights, key)
				if completed && err == nil {
					if d.offeringCache == nil {
						d.offeringCache = make(map[offeringRevisionKey]*hostv1.Offering)
					}
					stored := offering
					d.offeringCache[key] = &stored
				}
				flight.offering = offering
				if completed {
					flight.err = err
				} else {
					flight.err = errors.New("takoform v1: offering lookup aborted unexpectedly")
				}
				close(flight.done)
				d.offeringMu.Unlock()
			}()
			offering, err = d.client.GetOfferingRevision(ctx, id, revision)
			completed = true
		}()

		return offering, err
	}
}

func (d *providerData) selectOffering(ctx context.Context, formURL string, selection billingBinding) (hostv1.Offering, error) {
	if selection.revision != "" {
		offering, err := d.getOfferingRevision(ctx, selection.id, selection.revision)
		if err != nil {
			return hostv1.Offering{}, err
		}
		if offering.Form != formURL {
			return hostv1.Offering{}, fmt.Errorf("Offering %q revision %q belongs to %s, expected %s", selection.id, selection.revision, offering.Form, formURL)
		}
		return offering, nil
	}
	offerings, err := d.client.ListAllOfferings(ctx, formURL)
	if err != nil {
		return hostv1.Offering{}, err
	}
	var matches []hostv1.Offering
	var available []string
	for _, offering := range offerings {
		if offering.Form != formURL {
			continue
		}
		available = append(available, offering.ID+" ("+offering.Revision+")")
		if selection.id == "" || selection.id == offering.ID {
			matches = append(matches, offering)
		}
	}
	if len(matches) == 1 {
		return matches[0], nil
	}
	slices.Sort(available)
	choices := strings.Join(slices.Compact(available), ", ")
	if choices == "" {
		return hostv1.Offering{}, fmt.Errorf("the Host advertises no active Offering for %s", formURL)
	}
	if len(matches) == 0 {
		return hostv1.Offering{}, fmt.Errorf("Offering %q is unavailable for %s. Available offerings: %s", selection.id, formURL, choices)
	}
	return hostv1.Offering{}, fmt.Errorf("set offering_id and, if needed, offering_revision to select one Offering for %s. Available offerings: %s", formURL, choices)
}

func collectPages[T any](ctx context.Context, fetch func(hostv1.PageOptions) (hostv1.Page[T], error)) ([]T, error) {
	var results []T
	var page hostv1.PageOptions
	cursors := make(map[string]bool)
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		result, err := fetch(page)
		if err != nil {
			return nil, err
		}
		results = append(results, result.Items...)
		if result.NextCursor == nil {
			return results, nil
		}
		if cursors[*result.NextCursor] {
			return nil, errors.New("the Host repeated a pagination cursor")
		}
		cursors[*result.NextCursor] = true
		page.Cursor = result.NextCursor
	}
}
