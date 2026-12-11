package deploy

import (
	"testing"

	"github.com/heyblueteam/cobalt/internal/routerproto"
	"github.com/heyblueteam/cobalt/internal/server/cobaltfile"
	"github.com/heyblueteam/cobalt/internal/server/store"
)

func TestRouteTarget(t *testing.T) {
	t.Parallel()
	project := store.Project{ID: 7, Name: "my-api"}
	deployment := store.Deployment{ID: 101, ProjectID: project.ID, Number: 12}
	tests := []struct {
		name    string
		service *cobaltfile.Service
		want    routerproto.TargetV1
		wantErr bool
	}{
		{
			name: "public container",
			service: &cobaltfile.Service{
				Type: cobaltfile.TypeContainer, Port: 3000,
			},
			want: routerproto.TargetV1{
				Kind: routerproto.TargetHTTP, ProjectID: 7, ProjectName: "my-api",
				DeploymentID: 101, DeploymentNumber: 12, Host: "my-api-12-web", Port: 3000,
			},
		},
		{
			name: "static",
			service: &cobaltfile.Service{
				Type: cobaltfile.TypeStatic,
			},
			want: routerproto.TargetV1{
				Kind: routerproto.TargetStatic, ProjectID: 7, ProjectName: "my-api",
				DeploymentID: 101, DeploymentNumber: 12,
				StaticKey: routerproto.CanonicalStaticKey(7, 101),
			},
		},
		{
			name: "generator",
			service: &cobaltfile.Service{
				Type: cobaltfile.TypeGenerator,
			},
			want: routerproto.TargetV1{
				Kind: routerproto.TargetStatic, ProjectID: 7, ProjectName: "my-api",
				DeploymentID: 101, DeploymentNumber: 12,
				StaticKey: routerproto.CanonicalStaticKey(7, 101),
			},
		},
		{
			name: "exposed internally",
			service: &cobaltfile.Service{
				Type: cobaltfile.TypeContainer, Port: 3000, ExposedInternally: true,
			},
			want: routerproto.TargetV1{Kind: routerproto.TargetNone},
		},
		{name: "no web", want: routerproto.TargetV1{Kind: routerproto.TargetNone}},
		{
			name: "invalid port",
			service: &cobaltfile.Service{
				Type: cobaltfile.TypeContainer, Port: 65536,
			},
			wantErr: true,
		},
		{
			name: "unsupported type",
			service: &cobaltfile.Service{
				Type: cobaltfile.TypeCron,
			},
			wantErr: true,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			services := map[string]cobaltfile.Service{}
			if test.service != nil {
				services["web"] = *test.service
			}
			got, err := routeTarget(project, deployment, &cobaltfile.Cobaltfile{Services: services})
			if test.wantErr {
				if err == nil {
					t.Fatalf("routeTarget unexpectedly succeeded: %+v", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("routeTarget: %v", err)
			}
			if got != test.want {
				t.Fatalf("routeTarget = %+v, want %+v", got, test.want)
			}
			if err := routerproto.ValidateTarget(got); err != nil {
				t.Fatalf("routeTarget returned non-canonical target: %v", err)
			}
		})
	}
}
