package repository

import (
	"context"
	"time"

	"github.com/redis/go-redis/v9"
)

// User admission may hold both total and platform members. Renew both or
// neither. A transfer to Live, manual deletion, or expiration is terminal.
var refreshRegularSlotScript = redis.NewScript(`
 redis.replicate_commands()
 local now=tonumber(redis.call('TIME')[1])
 local ttl=tonumber(ARGV[1])
 for _,key in ipairs(KEYS) do
  local score=redis.call('ZSCORE', key, ARGV[2])
  if not score or tonumber(score)<=now-ttl then return {0,now} end
 end
 for _,key in ipairs(KEYS) do
  redis.call('ZADD',key,'XX',now,ARGV[2])
  redis.call('EXPIRE',key,ttl)
 end
 return {1,now}
`)

func (c *concurrencyCache) RegularSlotRefreshInterval() time.Duration {
	return time.Duration(c.slotTTLSeconds) * time.Second / 3
}

func (c *concurrencyCache) RefreshRegularSlot(ctx context.Context, accountID, userID int64, platform, requestID string) (bool, error) {
	index, id := userActiveIndexKey, userID
	keys := []string{userSlotKey(userID)}
	if accountID != 0 {
		index, id = accountActiveIndexKey, accountID
		keys[0] = accountSlotKey(accountID)
	} else if platform != "" {
		keys = append(keys, userPlatformSlotKey(userID, platform))
	}
	ok, now, err := runScriptInt64Pair(ctx, c.rdb, refreshRegularSlotScript, keys, c.slotTTLSeconds, requestID)
	if err != nil || ok != 1 {
		return false, err
	}
	c.touchActiveIndexAt(ctx, index, id, now+int64(c.slotTTLSeconds))
	return true, nil
}
