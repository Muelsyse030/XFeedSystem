package service

import (
	"math"
	"time"
)

type feedExposure struct {
	lastSeen time.Time
	count    int
}

func decodeFeedExposure(score int64) feedExposure {
	return feedExposure{lastSeen: time.Unix(score/16, 0), count: int(score % 16)}
}

func fatigue(age time.Duration, count int) float64 {
	if count <= 0 {
		return 1
	}
	tau := FatigueTau * time.Duration(min(count, FatigueCountCap))
	return 1 - FatigueP*math.Exp(-float64(max(age, 0))/float64(tau))
}
