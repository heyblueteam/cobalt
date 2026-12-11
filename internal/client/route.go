package client

import (
	"context"
	"fmt"

	"github.com/heyblueteam/cobalt/pkg/cobaltapi"
)

func (c *Client) GetProjectRoute(ctx context.Context, name string) (*cobaltapi.RouteStatus, error) {
	var status cobaltapi.RouteStatus
	if err := c.get(ctx, fmt.Sprintf("/api/projects/%s/route", name), &status); err != nil {
		return nil, err
	}
	return &status, nil
}

func (c *Client) MigrateProjectRouting(ctx context.Context, name string) (*cobaltapi.RouteStatus, error) {
	var status cobaltapi.RouteStatus
	if err := c.post(ctx, fmt.Sprintf("/api/projects/%s/route/migrate", name), nil, &status); err != nil {
		return nil, err
	}
	return &status, nil
}
