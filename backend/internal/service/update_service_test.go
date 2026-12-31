//go:build unit

package service

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type updateServiceCacheStub struct {
	data string
}

func (s *updateServiceCacheStub) GetUpdateInfo(context.Context) (string, error) {
	if s.data == "" {
		return "", errors.New("cache miss")
	}
	return s.data, nil
}

func (s *updateServiceCacheStub) SetUpdateInfo(_ context.Context, data string, _ time.Duration) error {
	s.data = data
	return nil
}

type updateServiceGitHubClientStub struct {
	release         *GitHubRelease
	latestErr       error
	recentReleases  []*GitHubRelease
	recentErr       error
	lastLatestRepo  string
	lastRecentRepo  string
	lastRecentLimit int
	latestCallCount int
}

func (s *updateServiceGitHubClientStub) FetchLatestRelease(_ context.Context, repo string) (*GitHubRelease, error) {
	s.lastLatestRepo = repo
	s.latestCallCount++
	if s.latestErr != nil {
		return nil, s.latestErr
	}
	return s.release, nil
}

func (s *updateServiceGitHubClientStub) FetchRecentReleases(_ context.Context, repo string, perPage int) ([]*GitHubRelease, error) {
	s.lastRecentRepo = repo
	s.lastRecentLimit = perPage
	if s.recentErr != nil {
		return nil, s.recentErr
	}
	if perPage > 0 && len(s.recentReleases) > perPage {
		return s.recentReleases[:perPage], nil
	}
	return s.recentReleases, nil
}

func (s *updateServiceGitHubClientStub) DownloadFile(context.Context, string, string, int64) error {
	panic("DownloadFile should not be called when no update is available")
}

func (s *updateServiceGitHubClientStub) FetchChecksumFile(context.Context, string) ([]byte, error) {
	panic("FetchChecksumFile should not be called when no update is available")
}

func TestUpdateServicePerformUpdateNoUpdateReturnsSentinel(t *testing.T) {
	svc := NewUpdateService(
		&updateServiceCacheStub{},
		&updateServiceGitHubClientStub{
			release: &GitHubRelease{
				TagName: "v0.1.132",
				Name:    "v0.1.132",
			},
		},
		"0.1.132",
		"release",
	)

	err := svc.PerformUpdate(context.Background())

	require.Error(t, err)
	require.True(t, errors.Is(err, ErrNoUpdateAvailable))
	require.ErrorIs(t, err, ErrNoUpdateAvailable)
}

func newRollbackTestService(current string, releases []*GitHubRelease) *UpdateService {
	return NewUpdateService(
		&updateServiceCacheStub{},
		&updateServiceGitHubClientStub{recentReleases: releases},
		current,
		"release",
	)
}

func TestUpdateServiceListRollbackVersionsFiltersAndCaps(t *testing.T) {
	releases := []*GitHubRelease{
		{TagName: "v0.1.148", PublishedAt: "2026-07-09T00:00:00Z"},                       // newer than current: excluded
		{TagName: "v0.1.147", PublishedAt: "2026-07-08T00:00:00Z"},                       // current: excluded
		{TagName: "v0.1.146-rc1", PublishedAt: "2026-07-07T12:00:00Z", Prerelease: true}, // prerelease: excluded
		{TagName: "v0.1.146", PublishedAt: "2026-07-07T00:00:00Z"},
		{TagName: "v0.1.145", PublishedAt: "2026-07-06T00:00:00Z", Draft: true}, // draft: excluded
		{TagName: "v0.1.144", PublishedAt: "2026-07-05T00:00:00Z"},
		{TagName: "v0.1.144", PublishedAt: "2026-07-05T00:00:00Z"}, // duplicate: excluded
		{TagName: "v0.1.143", PublishedAt: "2026-07-04T00:00:00Z"},
		{TagName: "v0.1.142", PublishedAt: "2026-07-03T00:00:00Z"}, // beyond cap of 3: excluded
	}
	svc := newRollbackTestService("0.1.147", releases)

	versions, err := svc.ListRollbackVersions(context.Background())

	require.NoError(t, err)
	require.Len(t, versions, 3)
	require.Equal(t, "0.1.146", versions[0].Version)
	require.Equal(t, "0.1.144", versions[1].Version)
	require.Equal(t, "0.1.143", versions[2].Version)
}

func TestUpdateServiceListRollbackVersionsSortsUnorderedInput(t *testing.T) {
	releases := []*GitHubRelease{
		{TagName: "v0.1.144"},
		{TagName: "v0.1.146"},
		{TagName: "v0.1.145"},
	}
	svc := newRollbackTestService("0.1.147", releases)

	versions, err := svc.ListRollbackVersions(context.Background())

	require.NoError(t, err)
	require.Len(t, versions, 3)
	require.Equal(t, "0.1.146", versions[0].Version)
	require.Equal(t, "0.1.145", versions[1].Version)
	require.Equal(t, "0.1.144", versions[2].Version)
}

func TestUpdateServiceListRollbackVersionsEmptyWhenNoneOlder(t *testing.T) {
	releases := []*GitHubRelease{
		{TagName: "v0.1.147"},
		{TagName: "v0.1.148"},
	}
	svc := newRollbackTestService("0.1.147", releases)

	versions, err := svc.ListRollbackVersions(context.Background())

	require.NoError(t, err)
	require.Empty(t, versions)
}

func TestUpdateServiceListRollbackVersionsPropagatesFetchError(t *testing.T) {
	svc := NewUpdateService(
		&updateServiceCacheStub{},
		&updateServiceGitHubClientStub{recentErr: errors.New("github unavailable")},
		"0.1.147",
		"release",
	)

	_, err := svc.ListRollbackVersions(context.Background())

	require.Error(t, err)
	require.Contains(t, err.Error(), "github unavailable")
}

func TestUpdateServiceRollbackToVersionRejectsDisallowedTargets(t *testing.T) {
	releases := []*GitHubRelease{
		{TagName: "v0.1.148"},
		{TagName: "v0.1.147"},
		{TagName: "v0.1.146"},
		{TagName: "v0.1.145"},
		{TagName: "v0.1.144"},
		{TagName: "v0.1.143"},
		{TagName: "v0.1.142"},
	}
	svc := newRollbackTestService("0.1.147", releases)

	for _, target := range []string{
		"",         // empty
		"0.1.147",  // current version
		"v0.1.147", // current version with prefix
		"0.1.148",  // newer than current
		"0.1.142",  // older than the 3 most recent
		"9.9.9",    // nonexistent
	} {
		err := svc.RollbackToVersion(context.Background(), target)
		require.ErrorIs(t, err, ErrRollbackVersionNotAllowed, "target %q should be rejected", target)
	}
}

func TestUpdateServiceRollbackToVersionAcceptsVPrefix(t *testing.T) {
	// No platform asset in the release: the target passes the allowlist check
	// and returns ErrInPlaceUpdateUnsupported instead of ErrRollbackVersionNotAllowed.
	releases := []*GitHubRelease{
		{TagName: "v0.1.147"},
		{TagName: "v0.1.146"},
	}
	svc := newRollbackTestService("0.1.147", releases)

	err := svc.RollbackToVersion(context.Background(), "v0.1.146")

	require.Error(t, err)
	require.NotErrorIs(t, err, ErrRollbackVersionNotAllowed)
	require.ErrorIs(t, err, ErrInPlaceUpdateUnsupported)
}

func TestUpdateServicePerformUpdatePropagatesFetchErrorAndRejectsUnsupportedSimpleRelease(t *testing.T) {
	t.Run("fetch error is propagated instead of returning ErrNoUpdateAvailable", func(t *testing.T) {
		svc := NewUpdateService(
			&updateServiceCacheStub{},
			&updateServiceGitHubClientStub{latestErr: errors.New("GitHub API returned 403")},
			"0.2.22-fork.23",
			"release",
		)

		err := svc.PerformUpdate(context.Background())
		require.Error(t, err)
		require.NotErrorIs(t, err, ErrNoUpdateAvailable)
		require.Contains(t, err.Error(), "GitHub API returned 403")
	})

	t.Run("simple release without platform archive returns ErrInPlaceUpdateUnsupported", func(t *testing.T) {
		svc := NewUpdateService(
			&updateServiceCacheStub{},
			&updateServiceGitHubClientStub{
				release: &GitHubRelease{
					TagName: "v0.2.22-fork.24",
					Name:    "Sub2API 0.2.22-fork.24 (Simple)",
				},
			},
			"0.2.22-fork.23",
			"release",
		)

		err := svc.PerformUpdate(context.Background())
		require.ErrorIs(t, err, ErrInPlaceUpdateUnsupported)
	})
}

func TestCompareVersionsForkAndSemverOrdering(t *testing.T) {
	cases := []struct {
		name string
		a    string
		b    string
		want int
	}{
		{name: "same fork version", a: "0.2.22-fork.23", b: "v0.2.22-fork.23", want: 0},
		{name: "build metadata ignored", a: "0.2.22-fork.23+snapshot-abc", b: "0.2.22-fork.23", want: 0},
		{name: "newer fork patch", a: "0.2.22-fork.23", b: "0.2.22-fork.24", want: -1},
		{name: "numeric fork ordering", a: "0.2.22-fork.9", b: "0.2.22-fork.10", want: -1},
		{name: "huge fork revision avoids int overflow", a: "0.2.22-fork.9223372036854775807", b: "0.2.22-fork.9223372036854775808", want: -1},
		{name: "fork newer than base", a: "0.2.22", b: "0.2.22-fork.1", want: -1},
		{name: "newer base beats older fork", a: "0.2.22-fork.23", b: "0.2.23", want: -1},
		{name: "newer base fork beats older fork", a: "0.2.22-fork.23", b: "0.2.23-fork.1", want: -1},
		{name: "prerelease older than release", a: "0.2.22-rc.1", b: "0.2.22", want: -1},
		{name: "prerelease older than fork", a: "0.2.22-rc.1", b: "0.2.22-fork.1", want: -1},
		{name: "prerelease fork sequence", a: "0.2.22-rc.1-fork.1", b: "0.2.22-rc.1-fork.2", want: -1},
		{name: "prerelease fork older than final", a: "0.2.22-rc.1-fork.2", b: "0.2.22", want: -1},
		{name: "standard prerelease alpha vs beta", a: "1.0.0-alpha.1", b: "1.0.0-beta.1", want: -1},
		{name: "standard prerelease numeric order", a: "1.0.0-rc.2", b: "1.0.0-rc.10", want: -1},
		{name: "semver numeric identifier before hyphenated identifier", a: "1.0.0-1", b: "1.0.0--1", want: -1},
		{name: "semver zero before hyphenated zero", a: "1.0.0-0", b: "1.0.0--0", want: -1},
		{name: "semver huge numeric prerelease before alpha", a: "1.0.0-9223372036854775808", b: "1.0.0-alpha", want: -1},
		{name: "double hyphen fork is not treated as fork revision", a: "0.2.22--fork.1", b: "0.2.22", want: -1},
		{name: "double fork tag is not mis-split as base fork", a: "0.2.22-fork.1-fork.2", b: "0.2.22", want: -1},
		{name: "triple fork tag is not mis-split by parity", a: "0.2.22-fork.1-fork.2-fork.3", b: "0.2.22", want: -1},
		{name: "triple fork tag sorts as ordinary prerelease against beta", a: "0.2.22-beta.1", b: "0.2.22-fork.1-fork.2-fork.3", want: -1},
		{name: "triple fork tag distinguishes non-split prerelease ordering from parity bug", a: "0.2.22-fork.1-fork.2-a", b: "0.2.22-fork.1-fork.2-fork.3", want: -1},
		{name: "current fork newer than older fork", a: "0.2.22-fork.23", b: "0.2.22-fork.22", want: 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pa, okA := parseVersion(tc.a)
			pb, okB := parseVersion(tc.b)
			require.True(t, okA, "expected %q to parse", tc.a)
			require.True(t, okB, "expected %q to parse", tc.b)
			require.Equal(t, tc.want, compareParsedVersions(pa, pb))
			// Antisymmetry: flipping arguments must invert the sign.
			require.Equal(t, -tc.want, compareParsedVersions(pb, pa))
		})
	}

	// Non-semver and incomplete tags must never trigger update alerts.
	for _, invalid := range []string{"nightly", "latest", "2026-12-31", "2026", "2026.12", "V1.0.0", "vv0.2.22-fork.24", "0.2.22-fork.01"} {
		_, ok := parseVersion(invalid)
		require.False(t, ok, "expected %q to be rejected as invalid semver", invalid)
		require.False(t, hasNewerVersion("0.2.22-fork.23", invalid), "invalid tag %q must not trigger HasUpdate", invalid)
	}
}

func TestUpdateServiceCheckUpdateUsesForkRepositoryAndInvalidatesForeignCache(t *testing.T) {
	now := strconv.FormatInt(time.Now().Unix(), 10)
	platformArchive := fmt.Sprintf("sub2api_0.2.22-fork.24_%s_%s.tar.gz", runtime.GOOS, runtime.GOARCH)

	t.Run("legacy cache without repo is invalidated and newer fork triggers update with capability flag", func(t *testing.T) {
		cache := &updateServiceCacheStub{
			data: `{"latest":"0.2.33","timestamp":` + now + `}`,
		}
		client := &updateServiceGitHubClientStub{
			release: &GitHubRelease{
				TagName: "v0.2.22-fork.24",
				Name:    "Sub2API 0.2.22-fork.24 (Simple)",
				HTMLURL: "https://github.com/Syh1906/sub2api/releases/tag/v0.2.22-fork.24",
			},
		}
		svc := NewUpdateService(cache, client, "0.2.22-fork.23", "release")

		info, err := svc.CheckUpdate(context.Background(), false)
		require.NoError(t, err)
		require.Equal(t, "Syh1906/sub2api", client.lastLatestRepo)
		require.Equal(t, 1, client.latestCallCount)
		require.Equal(t, "0.2.22-fork.24", info.LatestVersion)
		require.True(t, info.HasUpdate)
		require.False(t, info.InPlaceSupported)
		require.False(t, info.Cached)

		// Second call hits cache stored with matching repo and recomputes HasUpdate for a newer runner.
		cachedInfo, err := svc.CheckUpdate(context.Background(), false)
		require.NoError(t, err)
		require.Equal(t, 1, client.latestCallCount)
		require.True(t, cachedInfo.Cached)
		require.True(t, cachedInfo.HasUpdate)
		require.False(t, cachedInfo.InPlaceSupported)

		upToDateSvc := NewUpdateService(cache, client, "0.2.22-fork.24", "release")
		upToDateInfo, err := upToDateSvc.CheckUpdate(context.Background(), false)
		require.NoError(t, err)
		require.True(t, upToDateInfo.Cached)
		require.False(t, upToDateInfo.HasUpdate)
	})

	t.Run("explicit foreign repo cache is rejected on both normal lookup and error fallback", func(t *testing.T) {
		cache := &updateServiceCacheStub{
			data: `{"repo":"Wei-Shaw/sub2api","latest":"0.2.33","release_info":{"html_url":"https://github.com/Wei-Shaw/sub2api/releases/tag/v0.2.33"},"timestamp":` + now + `}`,
		}
		client := &updateServiceGitHubClientStub{
			latestErr: errors.New("GitHub API returned 403"),
		}
		svc := NewUpdateService(cache, client, "0.2.22-fork.23", "release")

		info, err := svc.CheckUpdate(context.Background(), false)
		require.NoError(t, err)
		require.Equal(t, "Syh1906/sub2api", client.lastLatestRepo)
		require.Equal(t, "0.2.22-fork.23", info.LatestVersion)
		require.False(t, info.HasUpdate)
		require.False(t, info.Cached)
		require.Contains(t, info.Warning, "GitHub API returned 403")
	})

	t.Run("malformed latest tags such as vv-prefixed or two-segment versions never trigger update even after cache round-trip", func(t *testing.T) {
		for _, badTag := range []string{"vv0.2.22-fork.24", "2026.12"} {
			cache := &updateServiceCacheStub{}
			svc := NewUpdateService(
				cache,
				&updateServiceGitHubClientStub{
					release: &GitHubRelease{TagName: badTag},
				},
				"0.2.22-fork.23",
				"release",
			)

			liveInfo, err := svc.CheckUpdate(context.Background(), false)
			require.NoError(t, err)
			require.False(t, liveInfo.HasUpdate, "live CheckUpdate must reject %q", badTag)
			require.Equal(t, badTag, liveInfo.LatestVersion)

			cachedInfo, err := svc.CheckUpdate(context.Background(), false)
			require.NoError(t, err)
			require.True(t, cachedInfo.Cached)
			require.False(t, cachedInfo.HasUpdate, "cached CheckUpdate must reject %q", badTag)
		}
	})

	t.Run("in_place_supported only accepts extractable tar.gz and ignores trailing signatures or unsupported formats", func(t *testing.T) {
		for _, unsupportedName := range []string{
			fmt.Sprintf("sub2api_0.2.22-fork.24_%s_%s.zip", runtime.GOOS, runtime.GOARCH),
			fmt.Sprintf("sub2api_0.2.22-fork.24_%s_%s.tgz", runtime.GOOS, runtime.GOARCH),
			fmt.Sprintf("sub2api_0.2.22-fork.24_%s_%s.deb", runtime.GOOS, runtime.GOARCH),
			fmt.Sprintf("sub2api_0.2.22-fork.24_%s_%s.tar.gz.sig", runtime.GOOS, runtime.GOARCH),
			fmt.Sprintf("sub2api_0.2.22-fork.24_%s_%s.TAR.GZ", runtime.GOOS, runtime.GOARCH),
			fmt.Sprintf("sub2api_0.2.22-fork.24_%s_%s_extra.tar.gz", runtime.GOOS, runtime.GOARCH),
		} {
			svc := NewUpdateService(
				&updateServiceCacheStub{},
				&updateServiceGitHubClientStub{
					release: &GitHubRelease{
						TagName: "v0.2.22-fork.24",
						Assets: []GitHubAsset{
							{
								Name:               unsupportedName,
								BrowserDownloadURL: "https://github.com/Syh1906/sub2api/releases/download/v0.2.22-fork.24/" + unsupportedName,
							},
						},
					},
				},
				"0.2.22-fork.23",
				"release",
			)
			info, err := svc.CheckUpdate(context.Background(), true)
			require.NoError(t, err)
			require.False(t, info.InPlaceSupported, "asset %q must not be reported as in-place supported", unsupportedName)
		}

		tarGzURL := "https://github.com/Syh1906/sub2api/releases/download/v0.2.22-fork.24/" + platformArchive
		sigName := platformArchive + ".sig"
		tarGzWithSig := NewUpdateService(
			&updateServiceCacheStub{},
			&updateServiceGitHubClientStub{
				release: &GitHubRelease{
					TagName: "v0.2.22-fork.24",
					Assets: []GitHubAsset{
						{
							Name:               platformArchive,
							BrowserDownloadURL: tarGzURL,
						},
						{
							Name:               sigName,
							BrowserDownloadURL: tarGzURL + ".sig",
						},
					},
				},
			},
			"0.2.22-fork.23",
			"release",
		)
		info, err := tarGzWithSig.CheckUpdate(context.Background(), true)
		require.NoError(t, err)
		require.True(t, info.InPlaceSupported)
		gotURL, _ := tarGzWithSig.findCompatibleReleaseAsset(info.ReleaseInfo.Assets)
		require.Equal(t, tarGzURL, gotURL, "trailing signature asset must not overwrite the .tar.gz archive URL")
	})
}

func TestUpdateServiceListRollbackVersionsSupportsForkTags(t *testing.T) {
	platformArchive := fmt.Sprintf("sub2api_0.2.22-fork.22_%s_%s.tar.gz", runtime.GOOS, runtime.GOARCH)
	recent := make([]*GitHubRelease, 0, 26)
	// First 16 entries contain invalid/newer/draft/prerelease items so only a >15 single-page window reaches candidates below.
	recent = append(recent,
		&GitHubRelease{TagName: "nightly"},
		&GitHubRelease{TagName: "2026-12-31"},
		&GitHubRelease{TagName: "2026.12"},
		&GitHubRelease{TagName: "vv0.2.22-fork.22"},
		&GitHubRelease{TagName: "v0.2.22-fork.24"},
		&GitHubRelease{TagName: "v0.2.22-fork.23"},
	)
	for i := range 10 {
		recent = append(recent, &GitHubRelease{
			TagName: fmt.Sprintf("v0.2.22-fork.%d", 30+i),
			Draft:   i%2 == 0,
		})
	}
	recent = append(recent,
		&GitHubRelease{TagName: "v0.2.22-fork.9"},
		&GitHubRelease{TagName: "v0.2.22-fork.10"},
		&GitHubRelease{TagName: "v0.2.22-fork.21"},
		&GitHubRelease{
			TagName: "v0.2.22-fork.22",
			Assets: []GitHubAsset{
				{
					Name:               platformArchive,
					BrowserDownloadURL: "https://github.com/Syh1906/sub2api/releases/download/v0.2.22-fork.22/" + platformArchive,
				},
			},
		},
		&GitHubRelease{TagName: "v0.2.22"},
	)

	client := &updateServiceGitHubClientStub{recentReleases: recent}
	svc := NewUpdateService(&updateServiceCacheStub{}, client, "0.2.22-fork.23", "release")

	versions, err := svc.ListRollbackVersions(context.Background())
	require.NoError(t, err)
	require.Equal(t, "Syh1906/sub2api", client.lastRecentRepo)
	require.Equal(t, 30, client.lastRecentLimit)
	require.Len(t, versions, 3)
	require.Equal(t, "0.2.22-fork.22", versions[0].Version)
	require.True(t, versions[0].InPlaceSupported)
	require.Equal(t, "0.2.22-fork.21", versions[1].Version)
	require.False(t, versions[1].InPlaceSupported)
	require.Equal(t, "0.2.22-fork.10", versions[2].Version)
	require.False(t, versions[2].InPlaceSupported)
}
