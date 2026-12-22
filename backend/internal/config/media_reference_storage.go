package config

import (
	"fmt"
	"net"
	"net/url"
	"strings"

	"github.com/spf13/viper"
)

type MediaReferenceStorageConfig struct {
	Enabled         bool   `mapstructure:"enabled"`
	Endpoint        string `mapstructure:"endpoint"`
	PublicEndpoint  string `mapstructure:"public_endpoint"`
	Bucket          string `mapstructure:"bucket"`
	AccessKeyID     string `mapstructure:"access_key_id"`
	SecretAccessKey string `mapstructure:"secret_access_key"`
}

func setMediaReferenceStorageDefaults() {
	viper.SetDefault("media_reference_storage.enabled", false)
	for _, name := range []string{"endpoint", "public_endpoint", "bucket", "access_key_id", "secret_access_key"} {
		viper.SetDefault("media_reference_storage."+name, "")
	}
}

func (c MediaReferenceStorageConfig) Validate() error {
	if !c.Enabled {
		return nil
	}
	for _, raw := range []string{c.Endpoint, c.PublicEndpoint} {
		u, err := url.Parse(raw)
		if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || (u.Path != "" && u.Path != "/") || (u.Scheme != "https" && u.Scheme != "http") {
			return fmt.Errorf("media_reference_storage endpoints must be HTTP(S) origins without credentials, path, query or fragment")
		}
	}
	u, _ := url.Parse(c.PublicEndpoint)
	ip := net.ParseIP(u.Hostname())
	if u.Scheme != "https" || (u.Port() != "" && u.Port() != "443") || ip != nil || !strings.Contains(u.Hostname(), ".") || strings.HasSuffix(strings.ToLower(u.Hostname()), ".localhost") {
		return fmt.Errorf("media_reference_storage.public_endpoint must be a public HTTPS domain")
	}
	if strings.TrimSpace(c.Bucket) == "" || strings.TrimSpace(c.AccessKeyID) == "" || strings.TrimSpace(c.SecretAccessKey) == "" {
		return fmt.Errorf("media_reference_storage requires a bucket and access credentials")
	}
	return nil
}
