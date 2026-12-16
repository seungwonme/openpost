package accountfeatures

import (
	"testing"

	"github.com/openpost/backend/internal/models"
	"github.com/openpost/backend/internal/platform"
	"github.com/stretchr/testify/require"
)

func TestAnalyticsAcceptsIndependentReadPermissions(t *testing.T) {
	s := &Service{}
	tiktok := platform.NewTikTokAdapterWithCapabilities("", "", "", platform.TikTokDefaultScopeCapabilities())
	for _, scope := range []string{"video.list", "user.info.stats"} {
		wanted, missing, _, available := s.supportForAnalytics(models.SocialAccount{GrantedScopes: scope}, tiktok)
		require.True(t, available)
		require.Empty(t, missing)
		require.Equal(t, []string{scope}, wanted)
	}
	_, missing, _, supported := s.supportForAnalytics(models.SocialAccount{GrantedScopes: "user.info.basic"}, tiktok)
	require.True(t, supported)
	require.ElementsMatch(t, []string{"video.list", "user.info.stats"}, missing)
	_, missing, _, available := s.supportForAnalytics(models.SocialAccount{GrantedScopes: "instagram_basic"}, platform.NewInstagramAdapter("", "", ""))
	require.True(t, available)
	require.Empty(t, missing)
}
