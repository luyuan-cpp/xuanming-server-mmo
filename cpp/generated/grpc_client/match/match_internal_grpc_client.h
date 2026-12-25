#pragma once
#include <chrono>
#include <string_view>
#include "entt/src/entt/entity/registry.hpp"
#include "core/network/grpc_client_call.h"

#include "rpc/service_metadata/match_internal_service_metadata.h"

namespace match {
#pragma region MatchInternalStartActivityBattle
// gRPC :path(线上契约,与 Go 侧一致)。
inline constexpr std::string_view kMatchInternalStartActivityBattleGrpcPath = "/match.MatchInternal/StartActivityBattle";
// done 必填且恰好调用一次,从不在 Send 栈内同步调用;为空 LOG_FATAL。响应只在回调期间有效。
void SendMatchInternalStartActivityBattle(entt::registry& registry, entt::entity nodeEntity, const ::match::StartActivityBattleRequest& request, GrpcDone<::match::StartActivityBattleResponse> done, const GrpcCallOptions& options = {});
// 类型擦除版只供元数据 sender 使用;动态类型不匹配时异步回 INTERNAL,不发出请求。
void SendMatchInternalStartActivityBattleErased(entt::registry& registry, entt::entity nodeEntity, const google::protobuf::Message& message, GrpcMessageDone done, const GrpcCallOptions& options);
#pragma endregion
#pragma region MatchInternalCancelActivityBattle
// gRPC :path(线上契约,与 Go 侧一致)。
inline constexpr std::string_view kMatchInternalCancelActivityBattleGrpcPath = "/match.MatchInternal/CancelActivityBattle";
// done 必填且恰好调用一次,从不在 Send 栈内同步调用;为空 LOG_FATAL。响应只在回调期间有效。
void SendMatchInternalCancelActivityBattle(entt::registry& registry, entt::entity nodeEntity, const ::match::CancelActivityBattleRequest& request, GrpcDone<::match::CancelActivityBattleResponse> done, const GrpcCallOptions& options = {});
// 类型擦除版只供元数据 sender 使用;动态类型不匹配时异步回 INTERNAL,不发出请求。
void SendMatchInternalCancelActivityBattleErased(entt::registry& registry, entt::entity nodeEntity, const google::protobuf::Message& message, GrpcMessageDone done, const GrpcCallOptions& options);
#pragma endregion
#pragma region MatchInternalCommitBattleOutcome
// gRPC :path(线上契约,与 Go 侧一致)。
inline constexpr std::string_view kMatchInternalCommitBattleOutcomeGrpcPath = "/match.MatchInternal/CommitBattleOutcome";
// done 必填且恰好调用一次,从不在 Send 栈内同步调用;为空 LOG_FATAL。响应只在回调期间有效。
void SendMatchInternalCommitBattleOutcome(entt::registry& registry, entt::entity nodeEntity, const ::match::CommitBattleOutcomeRequest& request, GrpcDone<::match::CommitBattleOutcomeResponse> done, const GrpcCallOptions& options = {});
// 类型擦除版只供元数据 sender 使用;动态类型不匹配时异步回 INTERNAL,不发出请求。
void SendMatchInternalCommitBattleOutcomeErased(entt::registry& registry, entt::entity nodeEntity, const google::protobuf::Message& message, GrpcMessageDone done, const GrpcCallOptions& options);
#pragma endregion
#pragma region MatchInternalSetSpectateFeatured
// gRPC :path(线上契约,与 Go 侧一致)。
inline constexpr std::string_view kMatchInternalSetSpectateFeaturedGrpcPath = "/match.MatchInternal/SetSpectateFeatured";
// done 必填且恰好调用一次,从不在 Send 栈内同步调用;为空 LOG_FATAL。响应只在回调期间有效。
void SendMatchInternalSetSpectateFeatured(entt::registry& registry, entt::entity nodeEntity, const ::match::SetSpectateFeaturedRequest& request, GrpcDone<::match::SetSpectateFeaturedResponse> done, const GrpcCallOptions& options = {});
// 类型擦除版只供元数据 sender 使用;动态类型不匹配时异步回 INTERNAL,不发出请求。
void SendMatchInternalSetSpectateFeaturedErased(entt::registry& registry, entt::entity nodeEntity, const google::protobuf::Message& message, GrpcMessageDone done, const GrpcCallOptions& options);
#pragma endregion
#pragma region MatchInternalAcquireTrialOccupancy
// gRPC :path(线上契约,与 Go 侧一致)。
inline constexpr std::string_view kMatchInternalAcquireTrialOccupancyGrpcPath = "/match.MatchInternal/AcquireTrialOccupancy";
// done 必填且恰好调用一次,从不在 Send 栈内同步调用;为空 LOG_FATAL。响应只在回调期间有效。
void SendMatchInternalAcquireTrialOccupancy(entt::registry& registry, entt::entity nodeEntity, const ::match::AcquireTrialOccupancyRequest& request, GrpcDone<::match::AcquireTrialOccupancyResponse> done, const GrpcCallOptions& options = {});
// 类型擦除版只供元数据 sender 使用;动态类型不匹配时异步回 INTERNAL,不发出请求。
void SendMatchInternalAcquireTrialOccupancyErased(entt::registry& registry, entt::entity nodeEntity, const google::protobuf::Message& message, GrpcMessageDone done, const GrpcCallOptions& options);
#pragma endregion
#pragma region MatchInternalReleaseTrialOccupancy
// gRPC :path(线上契约,与 Go 侧一致)。
inline constexpr std::string_view kMatchInternalReleaseTrialOccupancyGrpcPath = "/match.MatchInternal/ReleaseTrialOccupancy";
// done 必填且恰好调用一次,从不在 Send 栈内同步调用;为空 LOG_FATAL。响应只在回调期间有效。
void SendMatchInternalReleaseTrialOccupancy(entt::registry& registry, entt::entity nodeEntity, const ::match::ReleaseTrialOccupancyRequest& request, GrpcDone<::match::ReleaseTrialOccupancyResponse> done, const GrpcCallOptions& options = {});
// 类型擦除版只供元数据 sender 使用;动态类型不匹配时异步回 INTERNAL,不发出请求。
void SendMatchInternalReleaseTrialOccupancyErased(entt::registry& registry, entt::entity nodeEntity, const google::protobuf::Message& message, GrpcMessageDone done, const GrpcCallOptions& options);
#pragma endregion
#pragma region MatchInternalGetBattleCompletion
// gRPC :path(线上契约,与 Go 侧一致)。
inline constexpr std::string_view kMatchInternalGetBattleCompletionGrpcPath = "/match.MatchInternal/GetBattleCompletion";
// done 必填且恰好调用一次,从不在 Send 栈内同步调用;为空 LOG_FATAL。响应只在回调期间有效。
void SendMatchInternalGetBattleCompletion(entt::registry& registry, entt::entity nodeEntity, const ::match::GetBattleCompletionRequest& request, GrpcDone<::match::GetBattleCompletionResponse> done, const GrpcCallOptions& options = {});
// 类型擦除版只供元数据 sender 使用;动态类型不匹配时异步回 INTERNAL,不发出请求。
void SendMatchInternalGetBattleCompletionErased(entt::registry& registry, entt::entity nodeEntity, const google::protobuf::Message& message, GrpcMessageDone done, const GrpcCallOptions& options);
#pragma endregion
#pragma region MatchInternalGetBattleTerminalDecision
// gRPC :path(线上契约,与 Go 侧一致)。
inline constexpr std::string_view kMatchInternalGetBattleTerminalDecisionGrpcPath = "/match.MatchInternal/GetBattleTerminalDecision";
// done 必填且恰好调用一次,从不在 Send 栈内同步调用;为空 LOG_FATAL。响应只在回调期间有效。
void SendMatchInternalGetBattleTerminalDecision(entt::registry& registry, entt::entity nodeEntity, const ::match::GetBattleTerminalDecisionRequest& request, GrpcDone<::match::GetBattleTerminalDecisionResponse> done, const GrpcCallOptions& options = {});
// 类型擦除版只供元数据 sender 使用;动态类型不匹配时异步回 INTERNAL,不发出请求。
void SendMatchInternalGetBattleTerminalDecisionErased(entt::registry& registry, entt::entity nodeEntity, const google::protobuf::Message& message, GrpcMessageDone done, const GrpcCallOptions& options);
#pragma endregion
#pragma region MatchInternalListStrandedFormations
// gRPC :path(线上契约,与 Go 侧一致)。
inline constexpr std::string_view kMatchInternalListStrandedFormationsGrpcPath = "/match.MatchInternal/ListStrandedFormations";
// done 必填且恰好调用一次,从不在 Send 栈内同步调用;为空 LOG_FATAL。响应只在回调期间有效。
void SendMatchInternalListStrandedFormations(entt::registry& registry, entt::entity nodeEntity, const ::match::ListStrandedFormationsRequest& request, GrpcDone<::match::ListStrandedFormationsResponse> done, const GrpcCallOptions& options = {});
// 类型擦除版只供元数据 sender 使用;动态类型不匹配时异步回 INTERNAL,不发出请求。
void SendMatchInternalListStrandedFormationsErased(entt::registry& registry, entt::entity nodeEntity, const google::protobuf::Message& message, GrpcMessageDone done, const GrpcCallOptions& options);
#pragma endregion
#pragma region MatchInternalResolveStrandedFormation
// gRPC :path(线上契约,与 Go 侧一致)。
inline constexpr std::string_view kMatchInternalResolveStrandedFormationGrpcPath = "/match.MatchInternal/ResolveStrandedFormation";
// done 必填且恰好调用一次,从不在 Send 栈内同步调用;为空 LOG_FATAL。响应只在回调期间有效。
void SendMatchInternalResolveStrandedFormation(entt::registry& registry, entt::entity nodeEntity, const ::match::ResolveStrandedFormationRequest& request, GrpcDone<::match::ResolveStrandedFormationResponse> done, const GrpcCallOptions& options = {});
// 类型擦除版只供元数据 sender 使用;动态类型不匹配时异步回 INTERNAL,不发出请求。
void SendMatchInternalResolveStrandedFormationErased(entt::registry& registry, entt::entity nodeEntity, const google::protobuf::Message& message, GrpcMessageDone done, const GrpcCallOptions& options);
#pragma endregion
#pragma region MatchInternalListPendingBattleScripts
// gRPC :path(线上契约,与 Go 侧一致)。
inline constexpr std::string_view kMatchInternalListPendingBattleScriptsGrpcPath = "/match.MatchInternal/ListPendingBattleScripts";
// done 必填且恰好调用一次,从不在 Send 栈内同步调用;为空 LOG_FATAL。响应只在回调期间有效。
void SendMatchInternalListPendingBattleScripts(entt::registry& registry, entt::entity nodeEntity, const ::match::ListPendingBattleScriptsRequest& request, GrpcDone<::match::ListPendingBattleScriptsResponse> done, const GrpcCallOptions& options = {});
// 类型擦除版只供元数据 sender 使用;动态类型不匹配时异步回 INTERNAL,不发出请求。
void SendMatchInternalListPendingBattleScriptsErased(entt::registry& registry, entt::entity nodeEntity, const google::protobuf::Message& message, GrpcMessageDone done, const GrpcCallOptions& options);
#pragma endregion
#pragma region MatchInternalReviewBattleScript
// gRPC :path(线上契约,与 Go 侧一致)。
inline constexpr std::string_view kMatchInternalReviewBattleScriptGrpcPath = "/match.MatchInternal/ReviewBattleScript";
// done 必填且恰好调用一次,从不在 Send 栈内同步调用;为空 LOG_FATAL。响应只在回调期间有效。
void SendMatchInternalReviewBattleScript(entt::registry& registry, entt::entity nodeEntity, const ::match::ReviewBattleScriptRequest& request, GrpcDone<::match::ReviewBattleScriptResponse> done, const GrpcCallOptions& options = {});
// 类型擦除版只供元数据 sender 使用;动态类型不匹配时异步回 INTERNAL,不发出请求。
void SendMatchInternalReviewBattleScriptErased(entt::registry& registry, entt::entity nodeEntity, const google::protobuf::Message& message, GrpcMessageDone done, const GrpcCallOptions& options);
#pragma endregion
#pragma region MatchInternalStartGuildWarBattle
// gRPC :path(线上契约,与 Go 侧一致)。
inline constexpr std::string_view kMatchInternalStartGuildWarBattleGrpcPath = "/match.MatchInternal/StartGuildWarBattle";
// done 必填且恰好调用一次,从不在 Send 栈内同步调用;为空 LOG_FATAL。响应只在回调期间有效。
void SendMatchInternalStartGuildWarBattle(entt::registry& registry, entt::entity nodeEntity, const ::match::StartGuildWarBattleRequest& request, GrpcDone<::match::StartGuildWarBattleResponse> done, const GrpcCallOptions& options = {});
// 类型擦除版只供元数据 sender 使用;动态类型不匹配时异步回 INTERNAL,不发出请求。
void SendMatchInternalStartGuildWarBattleErased(entt::registry& registry, entt::entity nodeEntity, const google::protobuf::Message& message, GrpcMessageDone done, const GrpcCallOptions& options);
#pragma endregion
#pragma region MatchInternalReadPlayerTeams
// gRPC :path(线上契约,与 Go 侧一致)。
inline constexpr std::string_view kMatchInternalReadPlayerTeamsGrpcPath = "/match.MatchInternal/ReadPlayerTeams";
// done 必填且恰好调用一次,从不在 Send 栈内同步调用;为空 LOG_FATAL。响应只在回调期间有效。
void SendMatchInternalReadPlayerTeams(entt::registry& registry, entt::entity nodeEntity, const ::match::ReadPlayerTeamsRequest& request, GrpcDone<::match::ReadPlayerTeamsResponse> done, const GrpcCallOptions& options = {});
// 类型擦除版只供元数据 sender 使用;动态类型不匹配时异步回 INTERNAL,不发出请求。
void SendMatchInternalReadPlayerTeamsErased(entt::registry& registry, entt::entity nodeEntity, const google::protobuf::Message& message, GrpcMessageDone done, const GrpcCallOptions& options);
#pragma endregion
// 本文件所有 unary 调用此后使用的 deadline;启动时按目标节点类型设置。
void SetMatchInternalCallDeadline(std::chrono::milliseconds deadline);

}// namespace match
