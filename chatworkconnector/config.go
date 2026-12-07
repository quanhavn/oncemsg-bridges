// SPDX-License-Identifier: AGPL-3.0-or-later

package chatworkconnector

import (
	_ "embed"
	"strings"
	"text/template"
	"time"

	up "go.mau.fi/util/configupgrade"
	"gopkg.in/yaml.v3"
)

//go:embed example-config.yaml
var ExampleConfig string

type Config struct {
	DisplaynameTemplate string             `yaml:"displayname_template"`
	displaynameTemplate *template.Template `yaml:"-"`

	PollInterval     int `yaml:"poll_interval"`
	IdlePollInterval int `yaml:"idle_poll_interval"`
	SyncRooms        int `yaml:"sync_rooms"`
	RateLimitReserve int `yaml:"rate_limit_reserve"`
}

type umConfig Config

func (c *Config) UnmarshalYAML(node *yaml.Node) error {
	if err := node.Decode((*umConfig)(c)); err != nil {
		return err
	}
	return c.PostProcess()
}

func (c *Config) PostProcess() (err error) {
	c.displaynameTemplate, err = template.New("displayname").Parse(c.DisplaynameTemplate)
	return err
}

func upgradeConfig(helper up.Helper) {
	helper.Copy(up.Str, "displayname_template")
	helper.Copy(up.Int, "poll_interval")
	helper.Copy(up.Int, "idle_poll_interval")
	helper.Copy(up.Int, "sync_rooms")
	helper.Copy(up.Int, "rate_limit_reserve")
}

func (cc *ChatworkConnector) GetConfig() (string, any, up.Upgrader) {
	return ExampleConfig, &cc.Config, up.SimpleUpgrader(upgradeConfig)
}

func (c *Config) activeInterval() time.Duration {
	return time.Duration(max(c.PollInterval, 2)) * time.Second
}

func (c *Config) idleInterval() time.Duration {
	return max(time.Duration(c.IdlePollInterval)*time.Second, c.activeInterval())
}

type DisplaynameParams struct {
	Name         string
	ChatworkID   string
	Organization string
}

func (c *Config) FormatDisplayname(params DisplaynameParams) string {
	if c.displaynameTemplate == nil {
		if params.Name != "" {
			return params.Name
		}
		return params.ChatworkID
	}
	var buffer strings.Builder
	_ = c.displaynameTemplate.Execute(&buffer, params)
	return buffer.String()
}
