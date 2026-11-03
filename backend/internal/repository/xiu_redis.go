package repository

import "github.com/redis/go-redis/v9"

// Share the existing gateway Redis client with the selected telemetry/billing services.
func (c *gatewayCache) XiuRedis() *redis.Client { return c.rdb }
