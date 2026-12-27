package ai

import (
	"net"
	"testing"
	"time"

	"github.com/luyuancpp/muduoclient/muduo"
	"google.golang.org/protobuf/proto"

	base "proto/common/base"
	"proto/scene"
	"robot/generated/pb/game"
	"robot/logic/gameobject"
	"robot/metrics"
	"robot/pkg"
)

// 场景实时施法不收别的玩家(C++ PlayerSkillSystem::IsSceneCastTargetAllowed),所以机器人只对自己放;
// 自己的实体还没下发时一条都不发——假 gate 收到的第一条请求就必须是对自己放的那条。
func TestCastSkillTargetsOnlyItself(t *testing.T) {
	const ownEntity, skillID = uint64(4242), uint32(1101)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()
	first := make(chan *base.ClientRequest, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		codec, buf, chunk := &muduo.TcpCodec{}, []byte(nil), make([]byte, 4096)
		for {
			n, err := conn.Read(chunk)
			if err != nil {
				return
			}
			buf = append(buf, chunk[:n]...)
			if msg, _, err := codec.Decode(buf); err != nil {
				return
			} else if req, ok := msg.(*base.ClientRequest); ok {
				first <- req
				return
			}
		}
	}()

	client, err := pkg.NewGameClient("127.0.0.1", ln.Addr().(*net.TCPAddr).Port)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer client.Close()
	player := gameobject.NewPlayer(1001)
	player.SetOwnedSkillIDs([]uint32{skillID})
	ai := NewRobotAI(client, metrics.NewStats())
	ai.SetPlayer(player)

	ai.castSkill()
	player.SetEntityID(ownEntity)
	ai.castSkill()

	select {
	case req := <-first:
		var cast scene.ReleaseSkillRequest
		if err := proto.Unmarshal(req.GetBody(), &cast); err != nil {
			t.Fatalf("decode cast request: %v", err)
		}
		if req.GetMessageId() != game.SceneSkillClientPlayerReleaseSkillMessageId ||
			cast.GetTargetId() != ownEntity || cast.GetSkillTableId() != skillID {
			t.Fatalf("first request: message_id=%d target=%d skill=%d, want a cast of %d on own entity %d",
				req.GetMessageId(), cast.GetTargetId(), cast.GetSkillTableId(), skillID, ownEntity)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no cast request was sent within 5s")
	}
}
