package kubecommon

const (
	FlannelChartVersion = "v0.28.2"
	FlannelChartRepo    = "https://flannel-io.github.io/flannel/"
	FlannelNamespace    = "kube-flannel"
	FlannelDaemonSet    = "kube-flannel-ds"

	flannelImage    = "ghcr.io/flannel-io/flannel:" + FlannelChartVersion
	flannelCNIImage = "ghcr.io/flannel-io/flannel-cni-plugin:v1.9.0-flannel1"
)

// FlannelImages are the images the flannel release runs. The CNI plugin image
// stays upstream: the chart reads it from image_cni, which is not set.
func FlannelImages(prefix string) []string {
	image := flannelImage
	if prefix != "" {
		image = prefix + "flannel:" + FlannelChartVersion
	}
	return []string{image, flannelCNIImage}
}
