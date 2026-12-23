package store

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/zeromicro/go-zero/core/logx"
	"google.golang.org/protobuf/proto"

	dspb "proto/data_service"
	"shared/accountdirectory"
)

// 第三方登录渠道身份表(docs/design/rename-and-content-safety.md §6.5):在账号分片存最近一次登录拿到的
// channel(如 wechat_minigame / douyin_minigame)与 platform open_id;content_guard 调微信 msgSecCheck v2 时按此查 openid。
const AccountChannelIdentityTableName = "account_channel_identity"

const accountChannelIdentityDDL = "CREATE TABLE IF NOT EXISTS account_channel_identity (" +
	"account VARBINARY(191) NOT NULL COMMENT 'pb:1'," +
	"channel VARCHAR(32) NOT NULL DEFAULT '' COMMENT 'pb:2'," +
	"open_id VARCHAR(191) NOT NULL DEFAULT '' COMMENT 'pb:3'," +
	"updated_ms BIGINT UNSIGNED NOT NULL DEFAULT 0 COMMENT 'pb:4'," +
	"PRIMARY KEY(account)" +
	") ENGINE=InnoDB"

// UpsertChannelIdentity 在账号所在分片记录渠道与 open_id。login 每次第三方登录都调它,没变化时只有一次无锁读,不碰行锁
// (docs/design/player-data-tidb-scaling-plan.md §8.1 第 2 条)。
// 要写时先锁账号行:注销收尾(FinishDeletion)在同一把锁里把账号行和这一行一起删,收尾之后才到的登录看不到账号行,回 ErrMissing,
// 不会把已注销的人的 open_id 又写回来。
func (s *AccountDirectoryStore) UpsertChannelIdentity(ctx context.Context, account, channel, openID string) error {
	if !accountdirectory.ValidAccount(account) || len(channel) == 0 || len(channel) > 32 || len(openID) > 191 {
		return accountdirectory.ErrInvalid
	}
	db := s.shards.forAccount(account)
	var storedChannel, storedOpenID string
	err := db.QueryRowContext(ctx, "SELECT channel,open_id FROM "+AccountChannelIdentityTableName+" WHERE account=?", []byte(account)).
		Scan(&storedChannel, &storedOpenID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if err == nil && storedChannel == channel && storedOpenID == openID {
		return nil
	}
	return shardTx(ctx, db, func(tx *sql.Tx) error {
		if _, err := lockDirectoryState(ctx, tx, account, false); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx,
			"INSERT INTO "+AccountChannelIdentityTableName+" (account,channel,open_id,updated_ms) VALUES (?,?,?,UNIX_TIMESTAMP(CURRENT_TIMESTAMP(3))*1000) "+
				"ON DUPLICATE KEY UPDATE channel=VALUES(channel),open_id=VALUES(open_id),updated_ms=VALUES(updated_ms)",
			[]byte(account), channel, openID)
		return err
	})
}

// chatProfileReadTimeout 是替聊天读存档库的时限。chat 整次调用给 1.5 秒(go/chat/etc/chat.yaml 的 DataServiceRpc.Timeout),
// 存档库卡住时到点放手,目录那一半还来得及交回去。
const chatProfileReadTimeout = time.Second

// ChannelIdentityOfPlayer 返回角色的账号、渠道身份与账号创建时刻(新号判断)。只读账号目录,不碰存档库。
// 目录里不存在或已删角色返回 Found=false(不报错)。
func (s *AccountDirectoryStore) ChannelIdentityOfPlayer(ctx context.Context, player uint64) (*dspb.GetPlayerChannelIdentityResponse, error) {
	if player == 0 {
		return nil, accountdirectory.ErrInvalid
	}
	owned, err := s.Lookup(ctx, player)
	if errors.Is(err, accountdirectory.ErrMissing) {
		return &dspb.GetPlayerChannelIdentityResponse{Found: false}, nil
	}
	if err != nil {
		return nil, err
	}
	return s.ChannelIdentityOfAccount(ctx, owned.Account)
}

// ChatProfileOfPlayer 在 ChannelIdentityOfPlayer 之外,再从存档库读聊天要的等级(世界频道门槛)、聊天气泡与分享卡底纹。
func (s *AccountDirectoryStore) ChatProfileOfPlayer(ctx context.Context, player uint64) (*dspb.GetPlayerChannelIdentityResponse, error) {
	out, err := s.ChannelIdentityOfPlayer(ctx, player)
	if err != nil || !out.GetFound() {
		return out, err
	}
	if err := s.fillChatProfile(ctx, player, out); err != nil {
		return nil, err
	}
	return out, nil
}

// fillChatProfile 填存档库那一半(docs/design/rename-and-content-safety.md §7.6)。读不成不算这次查询失败,也不拿 0 级顶替:等级留空(PlayerLevel 为 nil),别的字段不动。
// 这样一个存档库不可用时,世界频道知道「等级没读到」,不会对满级玩家说等级不足;私聊只看建号时刻,照常能发。
// 只有调用方自己已经超时或取消才回错误。
func (s *AccountDirectoryStore) fillChatProfile(ctx context.Context, player uint64, out *dspb.GetPlayerChannelIdentityResponse) error {
	readCtx, cancel := context.WithTimeout(ctx, chatProfileReadTimeout)
	defer cancel()
	profile, err := s.readChatProfile(readCtx, player)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		logx.Errorf("[chat-profile] level of player %d cannot be read now; answered without it: %v", player, err)
		return nil
	}
	out.PlayerLevel = proto.Uint32(profile.level)
	out.ChatBubbleSkinId = profile.bubbleSkinID
	out.ShareCardSkinId = profile.shareCardSkinID
	return nil
}

// ChannelIdentityOfAccount 按账号返回渠道身份与账号创建时刻,不回角色等级。建角送检时角色还没发号,只能按账号查。
// 账号没有渠道身份(口令登录,或还没用第三方渠道登录过)时 channel、open_id 为空,不报错。
func (s *AccountDirectoryStore) ChannelIdentityOfAccount(ctx context.Context, account string) (*dspb.GetPlayerChannelIdentityResponse, error) {
	if !accountdirectory.ValidAccount(account) {
		return nil, accountdirectory.ErrInvalid
	}
	out := &dspb.GetPlayerChannelIdentityResponse{Found: true, Account: account}
	shard := s.shards.forAccount(account)
	err := shard.QueryRowContext(ctx,
		"SELECT created_ms FROM "+AccountDirectoryTableName+" WHERE account=?",
		[]byte(account)).Scan(&out.AccountCreatedMs)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	err = shard.QueryRowContext(ctx,
		"SELECT channel,open_id FROM "+AccountChannelIdentityTableName+" WHERE account=?",
		[]byte(account)).Scan(&out.Channel, &out.OpenId)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	return out, nil
}
