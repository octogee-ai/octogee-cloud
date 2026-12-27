package main

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"sync"
	"time"
)

var containerImageDigestRe = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)

func ObserveVmImages(ctx context.Context, engine DockerEngine) (GatewayVmImageSample, error) {
	obsCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	containers := make([]GatewayVmContainerImage, len(GatewayVmImageServices))
	errs := make([]error, len(GatewayVmImageServices))
	var wg sync.WaitGroup

	for i, name := range GatewayVmImageServices {
		wg.Add(1)
		go func(idx int, svcName string) {
			defer wg.Done()
			c, err := InspectContainer(obsCtx, engine, "octogee-"+svcName)
			if err != nil {
				errs[idx] = err
				return
			}
			if c == nil {
				containers[idx] = GatewayVmContainerImage{
					Name:           svcName,
					ImageReference: "",
					Digests:        []string{},
					Running:        false,
				}
				return
			}
			if c.Image == "" || !containerImageDigestRe.MatchString(c.Image) || c.Config == nil || c.Config.Image == "" {
				errs[idx] = fmt.Errorf("image inspection incomplete for %s", svcName)
				return
			}
			rawDigests, err := InspectImageDigests(obsCtx, engine, c.Image)
			if err != nil {
				errs[idx] = err
				return
			}
			seen := make(map[string]bool, len(rawDigests))
			digests := make([]string, 0, len(rawDigests))
			for _, d := range rawDigests {
				if !seen[d] {
					seen[d] = true
					digests = append(digests, d)
				}
			}
			sort.Strings(digests)
			running := c.State != nil && c.State.Running && !c.State.Paused
			containers[idx] = GatewayVmContainerImage{
				Name:           svcName,
				ImageReference: c.Config.Image,
				Digests:        digests,
				Running:        running,
			}
		}(i, name)
	}
	wg.Wait()

	if err := errors.Join(errs...); err != nil {
		return GatewayVmImageSample{}, err
	}
	var agentImg *GatewayVmContainerImage
	agent, err := InspectContainer(obsCtx, engine, AgentContainer)
	if err != nil {
		return GatewayVmImageSample{}, fmt.Errorf("inspect %s: %w", AgentContainer, err)
	}
	if agent != nil {
		if agent.Image == "" || !containerImageDigestRe.MatchString(agent.Image) || agent.Config == nil || agent.Config.Image == "" {
			return GatewayVmImageSample{}, fmt.Errorf("image inspection incomplete for %s", AgentContainer)
		}
		rawDigests, err := InspectImageDigests(obsCtx, engine, agent.Image)
		if err != nil {
			return GatewayVmImageSample{}, fmt.Errorf("inspect %s image digests: %w", AgentContainer, err)
		}
		seen := make(map[string]bool, len(rawDigests))
		digests := make([]string, 0, len(rawDigests))
		for _, d := range rawDigests {
			if !seen[d] {
				seen[d] = true
				digests = append(digests, d)
			}
		}
		sort.Strings(digests)
		running := agent.State != nil && agent.State.Running && !agent.State.Paused
		agentImg = &GatewayVmContainerImage{
			Name:           "agent",
			ImageReference: agent.Config.Image,
			Digests:        digests,
			Running:        running,
		}
	}

	sample := GatewayVmImageSample{Agent: agentImg, Containers: containers}
	if !IsGatewayVmImageSample(&sample) {
		return GatewayVmImageSample{}, errors.New("invalid Docker image observation")
	}
	return sample, nil
}
