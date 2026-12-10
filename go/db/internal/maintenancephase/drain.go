package maintenancephase

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"google.golang.org/protobuf/proto"
	pb "proto/common/database"
	"shared/authoritysql"
	"shared/drainproof"
)

// AuthorityPhase只负责既有Catalog对接；portable规则全部复用restore.go，不复制SQL事务或外部观察。
func AuthorityPhase(ctx context.Context, catalog *authoritysql.Catalog, runtime *drainproof.Runtime, action string, request *pb.SqlWriterMaintenanceReceipt, ticket *pb.SqlWriterFreezeTicket) (*pb.SqlWriterMaintenanceReceipt, error) {
	if catalog == nil || runtime == nil || request == nil {
		return nil, errors.New("authority phase wiring incomplete")
	}
	if err := ValidateAuthorityPlan(runtime.Plan); err != nil {
		return nil, err
	}
	sealed, err := authoritysql.SealMaintenanceRequest(request)
	if err != nil || !bytes.Equal(sealed.RequestDigest, request.RequestDigest) {
		return nil, errors.New("authority request digest does not match the original request")
	}
	sum := sha256.Sum256(runtime.Request.PlanProto)
	if !bytes.Equal(request.PlanProto, runtime.Request.PlanProto) || request.Evidence == nil || !bytes.Equal(request.RunId, runtime.Plan.RunId) || !bytes.Equal(request.Evidence.ManifestDigest, sum[:]) || request.Generation != runtime.Request.Generation {
		return nil, errors.New("authority phase changed the run or the full manifest")
	}
	// 已确认原件不重做外部观察；票据参数仍必须交回唯一Catalog owner核对绑定。
	// 这些Catalog调用首先读同ID原件，不会以认重为由重放副作用或接受另一个ticket。
	if existing, readErr := catalog.MaintenanceReceipt(ctx, request.RequestId); readErr == nil {
		if !bytes.Equal(existing.RequestDigest, request.RequestDigest) {
			return nil, errors.New("authority request ID already belongs to a different request")
		}
		switch action {
		case "advance":
			if request.Kind != pb.SqlWriterMaintenanceReceipt_PHASE_EVENT && request.Kind != pb.SqlWriterMaintenanceReceipt_ROLE_CLOSED && request.Kind != pb.SqlWriterMaintenanceReceipt_RELAY_QUIESCED {
				return nil, errors.New("advance receipt kind mismatch")
			}
			return existing, nil
		case "grant-ticket":
			if ticket == nil {
				return nil, errors.New("missing original ticket")
			}
			return catalog.GrantTicket(ctx, ticket, request)
		case "revoke-ticket":
			if ticket == nil {
				return nil, errors.New("missing original ticket")
			}
			return catalog.RevokeTicket(ctx, ticket.TicketId, request)
		case "freeze":
			if ticket == nil {
				return nil, errors.New("missing original ticket")
			}
			return catalog.Freeze(ctx, ticket.TicketId, request)
		case "release":
			if ticket == nil {
				return nil, errors.New("missing original ticket")
			}
			return catalog.Release(ctx, ticket.TicketId, request)
		default:
			return nil, errors.New("unknown authority phase")
		}
	} else if !errors.Is(readErr, sql.ErrNoRows) {
		return nil, readErr
	}
	readClosure := func(receipt *pb.SqlWriterMaintenanceReceipt) error {
		closure := receipt.Evidence.GetNonSqlClosure()
		if closure == nil {
			return errors.New("missing original nonSQL receipt")
		}
		root, err := catalog.MaintenanceReceipt(ctx, closure.RootClosedReceiptId)
		if err != nil {
			return err
		}
		relay, err := catalog.MaintenanceReceipt(ctx, closure.RelayQuiescedReceiptId)
		if err != nil {
			return err
		}
		return VerifyAuthorityEvidence(ctx, runtime.Plan, runtime.Request.PlanProto, receipt, root, relay)
	}
	switch action {
	case "advance":
		switch request.RunPhase {
		case pb.SqlWriterDrainRun_PLAN_FIXED:
			if request.Kind != pb.SqlWriterMaintenanceReceipt_PHASE_EVENT || request.AttemptRevision != 1 {
				return nil, errors.New("invalid PLAN_FIXED receipt")
			}
		case pb.SqlWriterDrainRun_ROOTS_CLOSED:
			if request.Kind != pb.SqlWriterMaintenanceReceipt_ROLE_CLOSED {
				return nil, errors.New("ROOTS_CLOSED is missing a ROLE_CLOSED receipt")
			}
			if err = VerifyAuthorityEvidence(ctx, runtime.Plan, runtime.Request.PlanProto, request, nil, nil); err != nil {
				return nil, err
			}
		case pb.SqlWriterDrainRun_DRAINING:
			if request.Kind == pb.SqlWriterMaintenanceReceipt_RELAY_QUIESCED {
				if err = VerifyAuthorityEvidence(ctx, runtime.Plan, runtime.Request.PlanProto, request, nil, nil); err != nil {
					return nil, err
				}
			} else if request.Kind != pb.SqlWriterMaintenanceReceipt_PHASE_EVENT {
				return nil, errors.New("wrong receipt kind for the DRAINING phase")
			}
		case pb.SqlWriterDrainRun_NON_SQL_CLOSED:
			if err = readClosure(request); err != nil {
				return nil, err
			}
		case pb.SqlWriterDrainRun_RELEASE_READY:
			if err = VerifyAuthorityReleaseReadiness(ctx, catalog, runtime.Plan, request); err != nil {
				return nil, err
			}
		case pb.SqlWriterDrainRun_PUBLICATION_REOPENED:
			if err = VerifyAuthorityPublicationReadiness(ctx, catalog, runtime.Plan, request); err != nil {
				return nil, err
			}
		case pb.SqlWriterDrainRun_ABORTED_CLOSED:
			// 失败阶段只保持closed，不产生正常nonSQL已排空或放流结论。
			if err = VerifyAuthorityEmergency(ctx, catalog, runtime.Plan, request, false); err != nil {
				return nil, err
			}
		default:
			return nil, errors.New("this phase must go through its ticket/freeze/release/prepare owner, Advance cannot skip phases")
		}
		next := &pb.SqlWriterDrainRun{OperationId: bytes.Clone(request.RunId), RequestDigest: bytes.Clone(request.RequestDigest), Generation: request.Generation, AttemptRevision: request.AttemptRevision, ManifestProto: bytes.Clone(request.PlanProto), ManifestDigest: sum[:], Phase: request.RunPhase}
		return catalog.Advance(ctx, next, request)
	case "grant-ticket":
		if ticket == nil {
			return nil, errors.New("missing formal freeze ticket")
		}
		if ticket.AuthorizationKind == pb.SqlWriterFreezeTicket_EMERGENCY_HOLD_FREEZE {
			if len(ticket.NonSqlReceiptDigest) != 0 {
				return nil, errors.New("emergency HOLD must not fill in a normal nonSQL digest")
			}
			if err = VerifyAuthorityEmergency(ctx, catalog, runtime.Plan, request, true); err != nil {
				return nil, err
			}
			return catalog.GrantTicket(ctx, ticket, request)
		}
		if ticket.AuthorizationKind != pb.SqlWriterFreezeTicket_NORMAL_DRAIN_FREEZE {
			return nil, errors.New("unknown freeze authorization kind")
		}
		prior, err := catalog.MaintenanceReceipt(ctx, request.PriorReceiptId)
		if err != nil {
			return nil, err
		}
		if prior.RunPhase != pb.SqlWriterDrainRun_NON_SQL_CLOSED || !bytes.Equal(prior.ReceiptDigest, ticket.NonSqlReceiptDigest) {
			return nil, errors.New("ticket does not consume the nonSQL receipt of the same attempt")
		}
		if err = readClosure(prior); err != nil {
			return nil, err
		}
		return catalog.GrantTicket(ctx, ticket, request)
	case "revoke-ticket":
		if ticket == nil {
			return nil, errors.New("revoke is missing the original ticket identity")
		}
		return catalog.RevokeTicket(ctx, ticket.TicketId, request)
	case "freeze":
		if ticket == nil {
			return nil, errors.New("freeze is missing the original ticket identity")
		}
		actual, err := catalog.FreezeTicket(ctx, ticket.TicketId)
		if err != nil {
			return nil, err
		}
		grant, err := catalog.MaintenanceReceipt(ctx, actual.GrantReceiptId)
		if err != nil {
			return nil, err
		}
		if !bytes.Equal(grant.ReceiptDigest, actual.GrantReceiptDigest) {
			return nil, errors.New("freeze ticket does not match its original grant receipt")
		}
		if actual.AuthorizationKind == pb.SqlWriterFreezeTicket_EMERGENCY_HOLD_FREEZE {
			if err = VerifyAuthorityEmergency(ctx, catalog, runtime.Plan, request, true); err != nil {
				return nil, err
			}
			return catalog.Freeze(ctx, ticket.TicketId, request)
		}
		prior, err := catalog.MaintenanceReceipt(ctx, grant.PriorReceiptId)
		if err != nil {
			return nil, err
		}
		if err = readClosure(prior); err != nil {
			return nil, err
		}
		return catalog.Freeze(ctx, ticket.TicketId, request)
	case "release":
		if ticket == nil {
			return nil, errors.New("release is missing the original consumed ticket")
		}
		prior, err := catalog.MaintenanceReceipt(ctx, request.PriorReceiptId)
		if err != nil {
			return nil, err
		}
		if prior.RunPhase != pb.SqlWriterDrainRun_RELEASE_READY || !bytes.Equal(prior.ReceiptDigest, request.PriorReceiptDigest) {
			return nil, errors.New("release is missing the original RELEASE_READY phase receipt")
		}
		if err = VerifyAuthorityReleaseReadiness(ctx, catalog, runtime.Plan, prior); err != nil {
			return nil, err
		}
		if !proto.Equal(prior.Evidence.GetReleaseReadiness(), request.Evidence.GetReleaseReadiness()) {
			return nil, errors.New("release replaced the original release-readiness evidence")
		}
		return catalog.Release(ctx, ticket.TicketId, request)
	default:
		return nil, errors.New("unknown authority phase")
	}
}

// ReadAuthorityOutcome是UNKNOWN之后的唯一续查入口，全部强读同一Catalog，不执行变更。
func ReadAuthorityOutcome(ctx context.Context, catalog *authoritysql.Catalog, requestID, runID, ticketID []byte) (*pb.SqlWriterMaintenanceReceipt, *pb.SqlWriterDrainRun, *pb.SqlWriterFreezeTicket, error) {
	receipt, receiptErr := catalog.MaintenanceReceipt(ctx, requestID)
	run, runErr := catalog.DrainRun(ctx, runID)
	var ticket *pb.SqlWriterFreezeTicket
	var ticketErr error
	if len(ticketID) != 0 {
		ticket, ticketErr = catalog.FreezeTicket(ctx, ticketID)
	}
	return receipt, run, ticket, errors.Join(receiptErr, runErr, ticketErr)
}

var _ proto.Message = (*pb.SqlWriterMaintenanceReceipt)(nil)
