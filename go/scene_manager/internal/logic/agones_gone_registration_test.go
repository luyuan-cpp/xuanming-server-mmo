package logic

// 撤销已不存在的 GameServer 上的场景节点登记(agones_gone_registration.go,docs/design/cross-zone-scene-travel.md §11.10)。
//
// GameServer 列表走真的 agones.K8sAllocator,底下是 client-go 的 dynamic fake(按标签过滤、续页令牌原样带回);
// etcd 用替身:按键读回登记,撤销租约时与真 etcd 一样把挂在它上面的键一起删。真集群上 GameServer 删除与 Pod 终止的先后、
// 真 etcd 的撤销与 C++ 进程失租后重注册,这里覆盖不到,只能冒烟。

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.etcd.io/etcd/api/v3/mvccpb"
	"go.etcd.io/etcd/api/v3/v3rpc/rpctypes"
	clientv3 "go.etcd.io/etcd/client/v3"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	clienttesting "k8s.io/client-go/testing"

	"scene_manager/internal/agones"
)

const goneTestNamespace = "mmorpg-zone-gone-test"

var goneTestGameServerGVR = schema.GroupVersionResource{Group: "agones.dev", Version: "v1", Resource: "gameservers"}

// goneTestGameServer 按部署模板的样子造一台本 zone 的 GameServer:mmorpg.io/zone 是 zone 名字,zone id 在 agones.ZoneIDLabelKey。
// podIP 为空 = status.addresses 里还没有 PodIP。
func goneTestGameServer(name, podIP string) *unstructured.Unstructured {
	status := map[string]any{"state": "Allocated"}
	if podIP != "" {
		status["addresses"] = []any{map[string]any{"type": "PodIP", "address": podIP}}
	}
	labels := map[string]any{"mmorpg.io/zone": "zone-name", agones.ZoneIDLabelKey: strconv.FormatUint(uint64(testZoneId), 10)}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "agones.dev/v1",
		"kind":       "GameServer",
		"metadata":   map[string]any{"name": name, "namespace": goneTestNamespace, "labels": labels},
		"status":     status,
	}}
}

// goneTestRegistrationValue 是 C++ 写进 etcd 的登记(NodeInfo 的 JSON;K8s 里 RPC 与 gRPC 端点都是 POD_IP)。
func goneTestRegistrationValue(nodeID uint32, uuid, podIP string) string {
	return fmt.Sprintf(`{"nodeId":%d,"nodeType":20,"sceneNodeType":0,"zoneId":%d,"nodeUuid":%q,"endpoint":{"ip":%q,"port":7000},"grpcEndpoint":{"ip":%q,"port":37000}}`,
		nodeID, testZoneId, uuid, podIP, podIP)
}

// goneTestStore 是 etcd 的替身:按键读回登记;撤销租约时与真 etcd 一样,挂在它上面的键一起删。
type goneTestStore struct {
	kvs       map[string]*mvccpb.KeyValue
	getErr    error
	revokeErr error
	gets      int
	revoked   []clientv3.LeaseID
}

func (s *goneTestStore) Get(_ context.Context, key string, _ ...clientv3.OpOption) (*clientv3.GetResponse, error) {
	s.gets++
	if s.getErr != nil {
		return nil, s.getErr
	}
	resp := &clientv3.GetResponse{}
	if kv, ok := s.kvs[key]; ok {
		resp.Kvs = []*mvccpb.KeyValue{kv}
	}
	return resp, nil
}

func (s *goneTestStore) Revoke(_ context.Context, id clientv3.LeaseID) (*clientv3.LeaseRevokeResponse, error) {
	if s.revokeErr != nil {
		return nil, s.revokeErr
	}
	s.revoked = append(s.revoked, id)
	for key, kv := range s.kvs {
		if kv.Lease == int64(id) {
			delete(s.kvs, key)
		}
	}
	return &clientv3.LeaseRevokeResponse{}, nil
}

// goneTestHarness:本 zone 的 GameServer(dynamic fake)、etcd 替身、可拨的时钟,以及接在它们上面的撤销循环。
type goneTestHarness struct {
	t       *testing.T
	client  *dynamicfake.FakeDynamicClient
	store   *goneTestStore
	revoker *goneRegistrationRevoker
	base    time.Time
	at      time.Time
}

func newGoneTestHarness(t *testing.T, gameServers ...*unstructured.Unstructured) *goneTestHarness {
	t.Helper()
	clearKnownNodesForTest()
	t.Cleanup(clearKnownNodesForTest)
	t.Cleanup(SetLeaderCheckForTest(func() bool { return true }))

	objects := make([]runtime.Object, 0, len(gameServers))
	for _, gs := range gameServers {
		objects = append(objects, gs)
	}
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{goneTestGameServerGVR: "GameServerList"}, objects...)
	h := &goneTestHarness{
		t:      t,
		client: client,
		store:  &goneTestStore{kvs: make(map[string]*mvccpb.KeyValue)},
		base:   time.Unix(1_800_000_000, 0),
	}
	h.revoker = newGoneRegistrationRevoker(agones.NewK8sAllocator(client, agones.K8sAllocatorOptions{}), h.store, goneTestNamespace)
	h.revoker.now = func() time.Time { return h.at }
	return h
}

// seedRegistration 往镜像与 etcd 替身里放同一条登记:节点 nodeID 在 podIP 上,实例号 uuid-<nodeID>,挂租约 lease。回它的 etcd 键。
func (h *goneTestHarness) seedRegistration(nodeID uint32, podIP string, lease int64) string {
	h.t.Helper()
	key := fmt.Sprintf("%snode_type/20/node_id/%d", sceneNodeZonePrefix(testZoneId), nodeID)
	value := goneTestRegistrationValue(nodeID, fmt.Sprintf("uuid-%d", nodeID), podIP)
	entry, ok := parseNodeEntry([]byte(value))
	require.True(h.t, ok)
	entry.createRevision = int64(100 + nodeID)
	knownNodesMu.Lock()
	knownNodes[key] = entry
	knownNodesMu.Unlock()
	h.store.kvs[key] = &mvccpb.KeyValue{Key: []byte(key), Value: []byte(value), CreateRevision: entry.createRevision, Lease: lease}
	return key
}

// tickAt 把时钟拨到起点之后 seconds 秒,跑循环的一拍。
func (h *goneTestHarness) tickAt(seconds int) {
	h.t.Helper()
	h.at = h.base.Add(time.Duration(seconds) * time.Second)
	h.revoker.tick(context.Background(), []uint32{testZoneId})
}

func (h *goneTestHarness) deleteGameServer(name string) {
	h.t.Helper()
	err := h.client.Resource(goneTestGameServerGVR).Namespace(goneTestNamespace).Delete(context.Background(), name, metav1.DeleteOptions{})
	require.NoError(h.t, err)
}

func (h *goneTestHarness) createGameServer(gs *unstructured.Unstructured) {
	h.t.Helper()
	_, err := h.client.Resource(goneTestGameServerGVR).Namespace(goneTestNamespace).Create(context.Background(), gs, metav1.CreateOptions{})
	require.NoError(h.t, err)
}

// newTwoGameServerHarness:gs-1 在 10.0.0.1、gs-2 在 10.0.0.2,节点 1 登记在 10.0.0.1(租约 0x11)。
func newTwoGameServerHarness(t *testing.T) (*goneTestHarness, string) {
	t.Helper()
	h := newGoneTestHarness(t, goneTestGameServer("gs-1", "10.0.0.1"), goneTestGameServer("gs-2", "10.0.0.2"))
	return h, h.seedRegistration(1, "10.0.0.1", 0x11)
}

// GameServer 删了:第一次「已不在」只记下,不满 30 秒不读回、不撤;满了之后读回 etcd,撤销读到的租约,其余登记不动。
func TestAgonesGoneRegistration_RevokesAfterTwoAbsencesThirtySecondsApart(t *testing.T) {
	h, gone := newTwoGameServerHarness(t)
	kept := h.seedRegistration(2, "10.0.0.2", 0x22)

	h.tickAt(0) // 两条登记的 IP 都在列表里:都见过了
	h.deleteGameServer("gs-1")
	h.tickAt(10) // 第一次「已不在」
	h.tickAt(39) // 才 29 秒
	require.Zero(t, h.store.gets, "不满 30 秒不读回、不撤")

	h.tickAt(40)
	require.Equal(t, []clientv3.LeaseID{0x11}, h.store.revoked, "撤销读回的那份租约")
	require.NotContains(t, h.store.kvs, gone, "租约撤了,挂在它上面的登记随之消失")
	require.Contains(t, h.store.kvs, kept)

	h.tickAt(80) // 镜像还留着那一条(单测里没有 watch):已经不跟踪,不会再读回、再撤
	require.Equal(t, 1, h.store.gets)
	require.Len(t, h.store.revoked, 1)
}

// 判不了的列表:请求失败、分页没取完、列表为空、有一台缺 PodIP。哪一种都不读回、不撤,不管持续多久。
// 每一种都让 10.0.0.1 不在列表里:哪一种被当成了证据,这里就会撤掉节点 1。
func TestAgonesGoneRegistration_UndecidableListsRevokeNothing(t *testing.T) {
	for _, tc := range []struct {
		name  string
		spoil func(h *goneTestHarness)
	}{
		{"list fails", func(h *goneTestHarness) {
			h.client.PrependReactor("list", "gameservers", func(clienttesting.Action) (bool, runtime.Object, error) {
				return true, nil, errors.New("apiserver unavailable")
			})
		}},
		{"partial page", func(h *goneTestHarness) {
			h.client.PrependReactor("list", "gameservers", func(clienttesting.Action) (bool, runtime.Object, error) {
				page := &unstructured.UnstructuredList{Object: map[string]any{
					"apiVersion": "agones.dev/v1",
					"kind":       "GameServerList",
					"metadata":   map[string]any{"continue": "next-page"},
				}}
				page.Items = []unstructured.Unstructured{*goneTestGameServer("gs-2", "10.0.0.2")}
				return true, page, nil
			})
		}},
		{"empty list", func(h *goneTestHarness) {
			h.deleteGameServer("gs-1")
			h.deleteGameServer("gs-2")
		}},
		{"a GameServer without PodIP", func(h *goneTestHarness) {
			h.deleteGameServer("gs-1")
			h.createGameServer(goneTestGameServer("gs-3", ""))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, _ := newTwoGameServerHarness(t)
			h.tickAt(0)
			tc.spoil(h)
			for _, at := range []int{10, 50, 90, 130} {
				h.tickAt(at)
			}
			require.Zero(t, h.store.gets)
			require.Empty(t, h.store.revoked)
		})
	}
}

// 判不了的轮次不清零也不算数:第一次「已不在」之后接着几轮判不了,再来一份完整列表仍不见它,从第一次算满 30 秒就撤。
func TestAgonesGoneRegistration_UndecidableRoundsKeepTheObservation(t *testing.T) {
	h, _ := newTwoGameServerHarness(t)
	h.tickAt(0)
	h.deleteGameServer("gs-1")
	h.tickAt(10) // 第一次「已不在」

	failing := true
	h.client.PrependReactor("list", "gameservers", func(clienttesting.Action) (bool, runtime.Object, error) {
		if failing {
			return true, nil, errors.New("apiserver unavailable")
		}
		return false, nil, nil
	})
	h.tickAt(20)
	h.tickAt(30)
	require.Zero(t, h.store.gets)

	failing = false
	h.tickAt(40) // 完整列表,仍不见它:从 10 秒那次算满 30 秒
	require.Equal(t, []clientv3.LeaseID{0x11}, h.store.revoked)
}

// 从没在完整列表里见过的登记(不归 Agones 管:本机进程、别的命名空间里的)不碰,不管多久。
func TestAgonesGoneRegistration_NeverSeenOnAGameServerIsNotTouched(t *testing.T) {
	h, _ := newTwoGameServerHarness(t)
	h.seedRegistration(9, "10.0.0.9", 0x99)
	for _, at := range []int{0, 10, 40, 80, 120} {
		h.tickAt(at)
	}
	require.Zero(t, h.store.gets)
	require.Empty(t, h.store.revoked)
}

// 中间又出现在列表里就重新算:第二次消失之后要再满 30 秒。
func TestAgonesGoneRegistration_ReappearingStartsOver(t *testing.T) {
	h, _ := newTwoGameServerHarness(t)
	h.tickAt(0)
	h.deleteGameServer("gs-1")
	h.tickAt(10) // 第一次「已不在」
	h.createGameServer(goneTestGameServer("gs-1b", "10.0.0.1"))
	h.tickAt(20) // 又在了
	h.deleteGameServer("gs-1b")
	h.tickAt(30) // 重新算起
	h.tickAt(50) // 从 10 秒算已有 40 秒,从 30 秒算才 20 秒
	require.Zero(t, h.store.gets)

	h.tickAt(60)
	require.Equal(t, []clientv3.LeaseID{0x11}, h.store.revoked)
}

// 30 秒从第一次拿到答复算到第二次发出请求:列表慢的时候,两次答复之间也不会短于 30 秒。
func TestAgonesGoneRegistration_SettleIsMeasuredBetweenAnswers(t *testing.T) {
	h, _ := newTwoGameServerHarness(t)
	slow := false
	h.client.PrependReactor("list", "gameservers", func(clienttesting.Action) (bool, runtime.Object, error) {
		if slow {
			h.at = h.at.Add(5 * time.Second) // 这一次列表用了 5 秒
		}
		return false, nil, nil
	})

	h.tickAt(0)
	h.deleteGameServer("gs-1")
	slow = true
	h.tickAt(10) // 10 秒发出、15 秒拿到:第一次「已不在」记作 15 秒
	slow = false
	h.tickAt(40) // 发出时离 15 秒才 25 秒
	require.Zero(t, h.store.gets)

	h.tickAt(45)
	require.Equal(t, []clientv3.LeaseID{0x11}, h.store.revoked)
}

// 读回的不是观察到的那一条就不撤:登记已不在、重新注册过(创建修订号与租约都换了)、换了实例或 IP、没挂租约。
// 这一条之后不再跟踪。
func TestAgonesGoneRegistration_RevokesOnlyTheRegistrationObservedGone(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(store *goneTestStore, key string)
	}{
		{"deleted", func(store *goneTestStore, key string) {
			delete(store.kvs, key)
		}},
		{"re-registered", func(store *goneTestStore, key string) {
			store.kvs[key].CreateRevision++
			store.kvs[key].Lease = 0x77
		}},
		{"another instance", func(store *goneTestStore, key string) {
			store.kvs[key].Value = []byte(goneTestRegistrationValue(1, "uuid-other", "10.0.0.1"))
		}},
		{"another ip", func(store *goneTestStore, key string) {
			store.kvs[key].Value = []byte(goneTestRegistrationValue(1, "uuid-1", "10.0.0.7"))
		}},
		{"no lease", func(store *goneTestStore, key string) {
			store.kvs[key].Lease = 0
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, key := newTwoGameServerHarness(t)
			h.tickAt(0)
			h.deleteGameServer("gs-1")
			h.tickAt(10)
			tc.edit(h.store, key)

			h.tickAt(40)
			require.Equal(t, 1, h.store.gets, "满 30 秒读回一次")
			require.Empty(t, h.store.revoked, "读回的不是那一条,不撤")
			h.tickAt(80)
			require.Equal(t, 1, h.store.gets, "这一条不再跟踪")
		})
	}
}

// 读回或撤销失败:观察照旧保留,下一轮重试。
func TestAgonesGoneRegistration_EtcdFailuresRetryNextRound(t *testing.T) {
	h, _ := newTwoGameServerHarness(t)
	h.tickAt(0)
	h.deleteGameServer("gs-1")
	h.tickAt(10)

	h.store.getErr = errors.New("etcd unavailable")
	h.tickAt(40)
	h.store.getErr = nil
	h.store.revokeErr = errors.New("etcd unavailable")
	h.tickAt(50)
	require.Empty(t, h.store.revoked)

	h.store.revokeErr = nil
	h.tickAt(60)
	require.Equal(t, []clientv3.LeaseID{0x11}, h.store.revoked)
	require.Equal(t, 3, h.store.gets)
}

// 租约已不在(到期了、被别人先撤了):登记已经在消失,不再重试。
func TestAgonesGoneRegistration_LeaseAlreadyGoneIsNotRetried(t *testing.T) {
	h, _ := newTwoGameServerHarness(t)
	h.tickAt(0)
	h.deleteGameServer("gs-1")
	h.tickAt(10)

	h.store.revokeErr = rpctypes.ErrLeaseNotFound
	h.tickAt(40)
	h.tickAt(50)
	require.Equal(t, 1, h.store.gets)
}

// 不在任时清掉全部观察;接任之后从头观察:没在新任期里见过的登记不撤,宁可等租约过期。
func TestAgonesGoneRegistration_FollowerForgetsItsObservations(t *testing.T) {
	h, _ := newTwoGameServerHarness(t)
	leading := true
	t.Cleanup(SetLeaderCheckForTest(func() bool { return leading }))

	h.tickAt(0)
	h.deleteGameServer("gs-1")
	h.tickAt(10)
	leading = false
	h.tickAt(20)
	leading = true
	for _, at := range []int{40, 80, 120} {
		h.tickAt(at)
	}
	require.Zero(t, h.store.gets)
	require.Empty(t, h.store.revoked)
}

// 登记的 IP:RPC 与 gRPC 端点填了一个就用它,都填了必须相同;拿不准的不撤。
func TestRegistrationPodIP(t *testing.T) {
	for _, tc := range []struct {
		rpcIP, grpcIP, want string
		ok                  bool
	}{
		{"10.0.0.1", "10.0.0.1", "10.0.0.1", true},
		{"10.0.0.1", "", "10.0.0.1", true},
		{"", "10.0.0.1", "10.0.0.1", true},
		{"10.0.0.1", "10.0.0.2", "", false},
		{"", "", "", false},
	} {
		var reg sceneNodeRegistration
		reg.Endpoint.IP, reg.GrpcEndpoint.IP = tc.rpcIP, tc.grpcIP
		got, ok := registrationPodIP(reg)
		require.Equal(t, tc.ok, ok, "%+v", tc)
		require.Equal(t, tc.want, got, "%+v", tc)
	}
}
