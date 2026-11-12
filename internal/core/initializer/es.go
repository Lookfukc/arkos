package initializer

import (
	"arkos/internal/config"
	"arkos/internal/global"
	"fmt"

	"github.com/elastic/go-elasticsearch/v8"
)

var Es *elasticsearch.Client

func InitES() error {
	es := config.Config.Elasticsearch
	if es.Scheme == "" {
		es.Scheme = "http" // 兜底
	}
	addr := fmt.Sprintf("%s://%s:%d", es.Scheme, es.Host, es.Port)
	cfg := elasticsearch.Config{Addresses: []string{addr}}
	if es.Username != "" {
		cfg.Username = es.Username
		cfg.Password = es.Password
	}
	client, err := elasticsearch.NewClient(cfg)
	if err != nil {
		return err
	}
	Es = client
	global.Log.Debug("连接elasticsearch成功...")
	return nil
}
