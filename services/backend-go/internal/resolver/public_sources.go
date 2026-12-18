// Legacy mirror-prefixed commands never access a mirror.
package resolver

import "context"

const SourcePublic Source = "public"

type PublicResolver struct{}

func NewPublicResolver() *PublicResolver { return &PublicResolver{} }
func (*PublicResolver) Source() Source   { return SourcePublic }
func (*PublicResolver) Resolve(_ context.Context, q string) (Track, error) {
	return Track{}, YouTubePlaybackError(q)
}
func (*PublicResolver) Search(_ context.Context, q string, _ int) ([]Track, error) {
	return nil, YouTubePlaybackError(q)
}
func (*PublicResolver) Download(_ context.Context, t Track, _ string, _ ProgressFunc) (DownloadResult, error) {
	return DownloadResult{}, YouTubePlaybackError(t.URL)
}
