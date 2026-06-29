package main

import (
	"os"

	"gopkg.in/yaml.v3"
)

type Route struct {
	Prefix string `yaml:"prefix"`
	Target string `yaml:"target"`
}
type Config struct {
	Routes []Route `yaml:"routes"`
}

func loadConfig(routes string) (Config, error) {
	data, err := os.ReadFile(routes)
	if err != nil {
		return Config{}, err

	}
	var config Config
	err = yaml.Unmarshal(data, &config)
	if err != nil {
		return Config{}, err

	}

	return config, nil
}
