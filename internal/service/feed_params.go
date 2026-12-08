package service

import (
	"os"
	"time"
)

const (
	FeedCandidateLimit  = 1000
	SessionTTL          = 30 * time.Minute
	SessionReuseWindow  = 3 * time.Second
	SessionMaxRounds    = 3
	SeenMaxSize         = 2 * FeedCandidateLimit
	SeenTTL             = 7 * 24 * time.Hour
	SeenCountResetAfter = SeenTTL
	CooldownWindow      = 2 * time.Hour
	FatigueP            = 0.9
	FatigueTau          = 12 * time.Hour
	FatigueCountCap     = 4
	JitterSigma         = 0.2
	DivWindow           = 6
	DivTopicPenalty     = 0.7
	DivTypePenalty      = 0.9
	ExploreEvery        = 8
	ExploreSlot         = 5
	ExploreMinRank      = 60
	AnonSeedBuckets     = 32
	AnonSeedRotate      = 10 * time.Minute
	AnonPageCacheTTL    = time.Minute
	PoolLocalCacheTTL   = 5 * time.Second
	FeatureCacheTTL     = time.Minute
)

func ForYouV2Enabled() bool {
	return os.Getenv("XFEED_FORYOU_V2") != "0"
}
