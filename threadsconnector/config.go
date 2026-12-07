// SPDX-License-Identifier: AGPL-3.0-or-later

package threadsconnector

import (
	_ "embed"
	"strings"
	"text/template"

	up "go.mau.fi/util/configupgrade"
	"gopkg.in/yaml.v3"
)

//go:embed example-config.yaml
var ExampleConfig string

type Config struct {
	DisplaynameTemplate string             `yaml:"displayname_template"`
	displaynameTemplate *template.Template `yaml:"-"`

	Proxy string `yaml:"proxy"`

	InboxPages          int  `yaml:"inbox_pages"`
	SyncMessageRequests bool `yaml:"sync_message_requests"`

	DisableTyping bool `yaml:"disable_typing"`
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
	helper.Copy(up.Str|up.Null, "proxy")
	helper.Copy(up.Int, "inbox_pages")
	helper.Copy(up.Bool, "sync_message_requests")
	helper.Copy(up.Bool, "disable_typing")
}

func (tc *ThreadsConnector) GetConfig() (string, any, up.Upgrader) {
	return ExampleConfig, &tc.Config, up.SimpleUpgrader(upgradeConfig)
}

type DisplaynameParams struct {
	DisplayName string
	Username    string
	ID          string
}

func (c *Config) FormatDisplayname(params DisplaynameParams) string {
	if c.displaynameTemplate == nil {
		if params.DisplayName != "" {
			return params.DisplayName
		}
		return params.Username
	}
	var buffer strings.Builder
	_ = c.displaynameTemplate.Execute(&buffer, params)
	return buffer.String()
}
