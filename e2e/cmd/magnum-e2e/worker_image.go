package main

import (
	"context"
	"fmt"
	"strings"

	gophercloud "github.com/gophercloud/gophercloud/v2"
	"github.com/gophercloud/gophercloud/v2/openstack"
	"github.com/gophercloud/gophercloud/v2/openstack/compute/v2/servers"
	"github.com/gophercloud/gophercloud/v2/openstack/containerinfra/v1/clustertemplates"
	"github.com/gophercloud/gophercloud/v2/openstack/image/v2/images"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// templateImage returns the image of the template the cluster is on.
func (r *runner) templateImage(ctx context.Context) (string, error) {
	c, err := r.getCluster(ctx)
	if err != nil {
		return "", fmt.Errorf("worker-image: get cluster: %w", err)
	}
	ct, err := clustertemplates.Get(ctx, r.magnum, c.ClusterTemplateID).Extract()
	if err != nil {
		return "", fmt.Errorf("worker-image: get template %q: %w", c.ClusterTemplateID, err)
	}
	return ct.ImageID, nil
}

// verifyWorkerImage asserts every default worker's Nova server runs the image
// of the template the cluster was just upgraded to: proof the fork re-imaged
// the workers, not just recorded a new nodegroup image_id. previousImage is
// the image of the template the cluster came from. A nodegroup left on its
// image is skipped, unless requireWorkerReimage is set and the upgrade
// brought another image.
func (r *runner) verifyWorkerImage(ctx context.Context, template, previousImage string) error {
	// Magnum answers a name several templates share with 409.
	templateID, err := r.resolveTemplateID(ctx, template)
	if err != nil {
		return fmt.Errorf("worker-image: resolve template %q: %w", template, err)
	}
	ct, err := clustertemplates.Get(ctx, r.magnum, templateID).Extract()
	if err != nil {
		return fmt.Errorf("worker-image: get template %q: %w", template, err)
	}
	ng, err := r.resolveNodeGroup(ctx, "worker")
	if err != nil {
		return err
	}
	glance, err := openstack.NewImageV2(r.provider, gophercloud.EndpointOpts{Region: r.cfg.region})
	if err != nil {
		return fmt.Errorf("locating Glance (image) endpoint: %w", err)
	}
	// Templates and nodegroups name an image by ID or by name.
	want := imageID(ctx, glance, ct.ImageID)
	mustReimage := r.cfg.requireWorkerReimage && imageID(ctx, glance, previousImage) != want
	if imageID(ctx, glance, ng.ImageID) != want {
		if mustReimage {
			return fmt.Errorf("worker-image: nodegroup %q stays on image %q although template %q moved the image from %q to %q", ng.Name, ng.ImageID, ct.Name, previousImage, ct.ImageID)
		}
		r.log("worker-image: SKIP — nodegroup %q stays on image %q (template %q has %q)", ng.Name, ng.ImageID, ct.Name, ct.ImageID)
		return nil
	}
	kc, err := r.k8sClient(ctx)
	if err != nil {
		return err
	}
	nova, err := r.computeClient()
	if err != nil {
		return err
	}
	nodes, err := kc.CoreV1().Nodes().List(ctx, metav1.ListOptions{
		LabelSelector: "magnum.openstack.org/nodegroup=" + ng.Name,
	})
	if err != nil {
		return fmt.Errorf("list %s nodes: %w", ng.Name, err)
	}
	if len(nodes.Items) == 0 && ng.NodeCount > 0 {
		return fmt.Errorf("worker-image: no k8s nodes labelled for nodegroup %s", ng.Name)
	}
	verified := 0
	for _, node := range nodes.Items {
		id := strings.TrimPrefix(node.Spec.ProviderID, "openstack:///")
		if id == "" || id == node.Spec.ProviderID {
			return fmt.Errorf("node %s: unexpected providerID %q", node.Name, node.Spec.ProviderID)
		}
		srv, err := servers.Get(ctx, nova, id).Extract()
		if err != nil {
			return fmt.Errorf("nova server %s (node %s): %w", id, node.Name, err)
		}
		imageID, _ := srv.Image["id"].(string)
		if imageID == "" {
			r.log("worker-image: SKIP node %s — server %s boots from a volume, Nova reports no image", node.Name, id)
			continue
		}
		img, err := images.Get(ctx, glance, imageID).Extract()
		if err != nil {
			return fmt.Errorf("image %q of server %s (node %s): %w", imageID, id, node.Name, err)
		}
		if img.ID != want && img.Name != ct.ImageID {
			return fmt.Errorf("worker-image: node %s server %s runs image %s (%s), want %s", node.Name, id, img.Name, img.ID, ct.ImageID)
		}
		verified++
	}
	if verified == 0 && len(nodes.Items) > 0 {
		if mustReimage {
			return fmt.Errorf("worker-image: no node of nodegroup %q could be checked: every server boots from a volume", ng.Name)
		}
		r.log("worker-image: SKIP — no node of nodegroup %q could be checked", ng.Name)
		return nil
	}
	r.log("worker-image: %d of %d node(s) of nodegroup %q run image %s", verified, len(nodes.Items), ng.Name, ct.ImageID)
	return nil
}

// imageID resolves an image reference to its ID. A reference Glance cannot
// resolve to one image is returned as it is.
func imageID(ctx context.Context, glance *gophercloud.ServiceClient, ref string) string {
	if img, err := images.Get(ctx, glance, ref).Extract(); err == nil {
		return img.ID
	}
	pages, err := images.List(glance, images.ListOpts{Name: ref}).AllPages(ctx)
	if err != nil {
		return ref
	}
	if named, err := images.ExtractImages(pages); err == nil && len(named) == 1 {
		return named[0].ID
	}
	return ref
}
