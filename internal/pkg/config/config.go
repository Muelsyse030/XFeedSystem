package config

import (
	"os"
	"path/filepath"
	"strings"

	"github.com/joho/godotenv"
	"github.com/spf13/viper"
)

type Config struct {
	Server struct {
		Port int `mapstructure:"port"`
	} `mapstructure:"server"`
	MySQL struct {
		DSN string `mapstructure:"dsn"`
	} `mapstructure:"mysql"`
	Redis struct {
		Addr     string `mapstructure:"addr"`
		Password string `mapstructure:"password"`
		DB       int    `mapstructure:"db"`
	} `mapstructure:"redis"`
	JWT struct {
		Secret         string `mapstructure:"secret"`
		ExpireDuration int    `mapstructure:"expire_hours"`
	} `mapstructure:"jwt"`
	COS struct {
		Enable    bool   `mapstructure:"enable"`
		Region    string `mapstructure:"region"`
		Bucket    string `mapstructure:"bucket"`
		SecretID  string `mapstructure:"secret_id"`
		SecretKey string `mapstructure:"secret_key"`
		BaseURL   string `mapstructure:"base_url"`
	} `mapstructure:"cos"`
	Meilisearch struct {
		Host   string `mapstructure:"host"`
		APIKey string `mapstructure:"api_key"`
		Index  string `mapstructure:"index"`
	} `mapstructure:"meilisearch"`
	Streams struct {
		Key   string `mapstructure:"key"`
		Group string `mapstructure:"group"`
	} `mapstructure:"streams"` // 组名固定写在 events 包，这里只需 key
	Worker struct {
		RelayEnabled   bool `mapstructure:"relay_enabled"`
		Batch          int  `mapstructure:"batch"`
		PollIntervalMs int  `mapstructure:"poll_interval_ms"`
	} `mapstructure:"worker"`
	Event struct {
		Relay struct {
			BatchSize  int `mapstructure:"batch_size"`
			IntervalMs int `mapstructure:"interval_ms"`
		} `mapstructure:"relay"`
		Consumer struct {
			BatchSize int `mapstructure:"batch_size"`
			BlockMs   int `mapstructure:"block_ms"`
		} `mapstructure:"consumer"`
		Counter struct {
			FlushIntervalMs int `mapstructure:"flush_interval_ms"`
			FlushBatchSize  int `mapstructure:"flush_batch_size"`
		} `mapstructure:"counter"`
	} `mapstructure:"event"`
	AI struct {
		BaseURL             string  `mapstructure:"base_url"`
		APIKey              string  `mapstructure:"api_key"`
		SmallModel          string  `mapstructure:"small_model"`
		LargeModel          string  `mapstructure:"large_model"`
		UseJSONSchema       bool    `mapstructure:"use_json_schema"`
		RPS                 float64 `mapstructure:"rps"`
		Burst               int     `mapstructure:"burst"`
		MaxRetries          int     `mapstructure:"max_retries"`
		PerAttemptTimeoutMs int     `mapstructure:"per_attempt_timeout_ms"`
	} `mapstructure:"ai"`
}

func LoadConfig() (*Config, error) {
	// 配置路径：优先使用环境变量 CONFIG_PATH，默认 ./configs
	configPath := os.Getenv("CONFIG_PATH")
	if configPath == "" {
		configPath = "./configs"
	}

	viper.SetConfigName("config")
	viper.SetConfigType("yaml")
	viper.AddConfigPath(configPath)

	// 环境变量覆盖 yaml 配置（只对显式 SetEnvPrefix+BindEnv 的 key 生效）
	viper.SetEnvPrefix("XFEED")
	viper.SetEnvKeyReplacer(strings.NewReplacer(".", "_"))
	viper.AutomaticEnv()

	viper.BindEnv("cos.enable")
	viper.BindEnv("cos.region")
	viper.BindEnv("cos.bucket")
	viper.BindEnv("cos.secret_id")
	viper.BindEnv("cos.secret_key")
	viper.BindEnv("cos.base_url")
	viper.BindEnv("jwt.secret")
	viper.BindEnv("server.port")
	viper.BindEnv("mysql.dsn")
	viper.BindEnv("redis.addr")
	viper.BindEnv("redis.password")
	viper.BindEnv("meilisearch.host")
	viper.BindEnv("meilisearch.api_key")
	viper.BindEnv("meilisearch.index")
	viper.BindEnv("streams.key")
	viper.BindEnv("worker.relay_enabled")
	viper.BindEnv("worker.batch")
	viper.BindEnv("worker.poll_interval_ms")
	viper.SetDefault("ai.use_json_schema", true)
	viper.BindEnv("ai.base_url")
	viper.BindEnv("ai.api_key")
	viper.BindEnv("ai.small_model")
	viper.BindEnv("ai.large_model")
	viper.BindEnv("ai.use_json_schema")
	viper.BindEnv("ai.rps")
	viper.BindEnv("ai.burst")
	viper.BindEnv("ai.max_retries")
	viper.BindEnv("ai.per_attempt_timeout_ms")

	if err := viper.ReadInConfig(); err != nil {
		return nil, err
	}

	// 从 .env 文件只读取密钥（进程环境变量优先，不影响其他配置）
	envMap := loadEnvFile(configPath)
	if ak, ok := envMap["XFEED_COS_SECRET_ID"]; ok && ak != "" && os.Getenv("XFEED_COS_SECRET_ID") == "" {
		viper.Set("cos.secret_id", ak)
	}
	if sk, ok := envMap["XFEED_COS_SECRET_KEY"]; ok && sk != "" && os.Getenv("XFEED_COS_SECRET_KEY") == "" {
		viper.Set("cos.secret_key", sk)
	}
	if aiKey, ok := envMap["XFEED_AI_API_KEY"]; ok && aiKey != "" && os.Getenv("XFEED_AI_API_KEY") == "" {
		viper.Set("ai.api_key", aiKey)
	}

	var config Config
	if err := viper.Unmarshal(&config); err != nil {
		return nil, err
	}

	if config.Event.Relay.BatchSize <= 0 {
		config.Event.Relay.BatchSize = 500
	}
	if config.Event.Relay.IntervalMs <= 0 {
		config.Event.Relay.IntervalMs = 100
	}
	if config.Event.Consumer.BatchSize <= 0 {
		config.Event.Consumer.BatchSize = 64
	}
	if config.Event.Consumer.BlockMs <= 0 {
		config.Event.Consumer.BlockMs = 100
	}
	if config.Event.Counter.FlushIntervalMs <= 0 {
		config.Event.Counter.FlushIntervalMs = 2000
	}
	if config.Event.Counter.FlushBatchSize <= 0 {
		config.Event.Counter.FlushBatchSize = 500
	}
	if strings.TrimSpace(config.AI.BaseURL) == "" {
		config.AI.BaseURL = "http://127.0.0.1:18081"
	}
	if strings.TrimSpace(config.AI.SmallModel) == "" {
		config.AI.SmallModel = "mock-small"
	}
	if strings.TrimSpace(config.AI.LargeModel) == "" {
		config.AI.LargeModel = "mock-large"
	}
	if config.AI.PerAttemptTimeoutMs <= 0 {
		config.AI.PerAttemptTimeoutMs = 8000
	}
	return &config, nil
}

// loadEnvFile 查找并解析 .env 文件，只返回 map，不修改进程环境变量
func loadEnvFile(configPath string) map[string]string {
	candidates := []string{"/opt/xfeed/.env"}
	if wd, err := os.Getwd(); err == nil {
		candidates = append(candidates, filepath.Join(wd, ".env"))
	}
	if configPath != "" {
		candidates = append(candidates, filepath.Join(configPath, "..", ".env"))
	}
	for _, f := range candidates {
		if m, err := godotenv.Read(f); err == nil {
			return m
		}
	}
	return nil
}
