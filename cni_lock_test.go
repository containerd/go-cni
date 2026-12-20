/*
   Copyright The containerd Authors.

   Licensed under the Apache License, Version 2.0 (the "License");
   you may not use this file except in compliance with the License.
   You may obtain a copy of the License at

       http://www.apache.org/licenses/LICENSE-2.0

   Unless required by applicable law or agreed to in writing, software
   distributed under the License is distributed on an "AS IS" BASIS,
   WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
   See the License for the specific language governing permissions and
   limitations under the License.
*/

package cni

import (
	"context"
	"testing"
	"time"

	cnilibrary "github.com/containernetworking/cni/libcni"
	"github.com/containernetworking/cni/pkg/types"
	types100 "github.com/containernetworking/cni/pkg/types/100"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// blockingCNI is a fake CNI whose plugin invocations block until release is
// closed, standing in for a slow plugin.
type blockingCNI struct {
	cnilibrary.CNI
	entered chan struct{}
	release chan struct{}
}

func (b *blockingCNI) block(ctx context.Context) error {
	b.entered <- struct{}{}
	select {
	case <-b.release:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (b *blockingCNI) AddNetworkList(ctx context.Context, _ *cnilibrary.NetworkConfigList, _ *cnilibrary.RuntimeConf) (types.Result, error) {
	return &types100.Result{CNIVersion: "1.0.0"}, b.block(ctx)
}

func (b *blockingCNI) DelNetworkList(ctx context.Context, _ *cnilibrary.NetworkConfigList, _ *cnilibrary.RuntimeConf) error {
	return b.block(ctx)
}

func (b *blockingCNI) CheckNetworkList(ctx context.Context, _ *cnilibrary.NetworkConfigList, _ *cnilibrary.RuntimeConf) error {
	return b.block(ctx)
}

// TestSlowOperationDoesNotBlockLoadOrStatus checks that a plugin invocation in
// flight does not hold up Load, and through a pending Load, Status.
func TestSlowOperationDoesNotBlockLoadOrStatus(t *testing.T) {
	const nsPath = "/proc/12345/ns/net"

	ops := map[string]func(l *libcni) error{
		"Setup": func(l *libcni) error {
			_, err := l.Setup(context.Background(), "container-id1", nsPath)
			return err
		},
		"SetupSerially": func(l *libcni) error {
			_, err := l.SetupSerially(context.Background(), "container-id1", nsPath)
			return err
		},
		"Remove": func(l *libcni) error {
			return l.Remove(context.Background(), "container-id1", nsPath)
		},
		"Check": func(l *libcni) error {
			return l.Check(context.Background(), "container-id1", nsPath)
		},
	}

	for name, op := range ops {
		t.Run(name, func(t *testing.T) {
			l := defaultCNIConfig()
			_, confDir := makeFakeCNIConfig(t)
			l.pluginConfDir = confDir
			l.networkCount = 2
			require.NoError(t, l.Load(WithAllConf))

			slow := &blockingCNI{
				entered: make(chan struct{}, len(l.networks)),
				release: make(chan struct{}),
			}
			for _, n := range l.networks {
				n.cni = slow
			}

			done := make(chan error, 1)
			go func() { done <- op(l) }()

			// Wait until the operation is inside a plugin.
			select {
			case <-slow.entered:
			case <-time.After(10 * time.Second):
				close(slow.release)
				t.Fatal("operation never reached the plugin")
			}

			// Load takes the write lock and Status the read lock, with the
			// operation still running.
			reloaded := make(chan error, 1)
			go func() {
				if err := l.Load(WithAllConf); err != nil {
					reloaded <- err
					return
				}
				reloaded <- l.Status()
			}()

			select {
			case err := <-reloaded:
				assert.NoError(t, err)
			case <-time.After(10 * time.Second):
				close(slow.release)
				t.Fatal("Load or Status blocked behind an in-flight operation")
			}

			// The operation was started before Load, so it must finish
			// against the networks it started with.
			close(slow.release)
			select {
			case err := <-done:
				assert.NoError(t, err)
			case <-time.After(10 * time.Second):
				t.Fatal("operation did not finish after the plugin returned")
			}
		})
	}
}
