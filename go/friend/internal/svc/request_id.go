package svc

import (
	"errors"
	"time"

	dspb "proto/data_service"
	"shared/idsegment"
)

// RequestIDBizTag 必须登记在 data_service 的 IdSegment.Tags 里(config.go 的 DefaultIdSegmentTags、
// etc/data_service.yaml、tools/scripts/k8s_deploy.ps1 三处同加),没登记发号一律被拒。所有种类共用一个计数器,
// 登记只拦拼错的 tag,不建行、不播种。申请代次不从
// friend 节点编号或墙钟推导，服务重启、扩副本和时钟回拨不能重复发号。
const RequestIDBizTag = "friend_request"

func NewRequestIDSegment(client dspb.DataServiceClient) (*idsegment.Client, error) {
	if client == nil {
		return nil, errors.New("friend request ID source requires a data_service client")
	}
	return idsegment.New(idsegment.Adapt(client.AllocateIdSegment,
		func(tag string, step uint32) *dspb.AllocateIdSegmentRequest {
			return &dspb.AllocateIdSegmentRequest{BizTag: tag, Step: step}
		}), idsegment.Options{
		BizTag: RequestIDBizTag, Step: 1000, MinStep: 100, MaxStep: 100000,
		FetchTimeout: 1500 * time.Millisecond,
	})
}
