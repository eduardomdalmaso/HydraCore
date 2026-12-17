package application

import (
	"context"
	"log"
	"time"

	"hydrastream/internal/domain"
	"hydrastream/internal/ports"
)

// Role returns the configured cluster role (master or slave).
func (b *BalancerService) Role() domain.NodeRole {
	return b.role
}

// NodeID returns this server's unique cluster identifier.
func (b *BalancerService) NodeID() string {
	return b.nodeID
}

// LocalIP returns the detected LAN IPv4 of this server.
func (b *BalancerService) LocalIP() string {
	return b.localIP
}

// HasMesh reports whether NATS ClusterMesh is currently attached.
func (b *BalancerService) HasMesh() bool {
	return b.getMesh() != nil
}

func (b *BalancerService) getMesh() ports.ClusterMesh {
	if b == nil {
		return nil
	}
	b.mu.RLock()
	m := b.mesh
	b.mu.RUnlock()
	return m
}

// AttachMesh dynamically connects a running Slave/Recording Server to a discovered Master's NATS mesh without restart.
func (b *BalancerService) AttachMesh(ctx context.Context, mesh ports.ClusterMesh) {
	if b == nil || mesh == nil {
		return
	}
	b.mu.Lock()
	old := b.mesh
	b.mesh = mesh
	b.startedAt = time.Now().UTC()
	b.mu.Unlock()
	if old != nil {
		old.Close()
	}
	if err := mesh.SubscribeNodeCommands(b.nodeID, b.handleRemoteAssign, b.handleRemoteUnassign); err != nil {
		log.Printf("⚠️ [Cluster] Failed to subscribe node commands on live attach for %s: %v\n", b.nodeID, err)
	}
	if err := mesh.SubscribeHeartbeats(b.recordNodeHeartbeat); err != nil {
		log.Printf("⚠️ [Cluster] Failed to subscribe heartbeats on live attach: %v\n", err)
	}
	b.publishLocalHeartbeat(ctx)
}

// IsMasterOnline reports whether a Master node is reachable within NodeTTL.
// Master nodes always return true; Slave nodes monitor Master heartbeats over NATS.
func (b *BalancerService) IsMasterOnline() bool {
	if b == nil || b.role == domain.NodeRoleMaster {
		return true
	}
	if b.getMesh() == nil {
		return false
	}

	ttl := b.cfg.NodeTTL
	if ttl <= 0 {
		ttl = 8 * time.Second
	}

	b.mu.RLock()
	defer b.mu.RUnlock()

	now := time.Now().UTC()
	sawMaster := false
	for _, n := range b.nodes {
		if n.Role != domain.NodeRoleMaster {
			continue
		}
		sawMaster = true
		if n.Status != domain.NodeStatusOffline && now.Sub(n.LastHeartbeat) <= ttl {
			return true
		}
	}
	if sawMaster {
		return false
	}
	return now.Sub(b.startedAt) < ttl
}
