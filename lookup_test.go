package vcd

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type lookupFixture struct {
	*sessionFixture
	templateReads atomic.Int32
	lookups       atomic.Int32 // every request except the create itself
	templateHREF  atomic.Value
	failPolicy    atomic.Bool
	failTemplate  atomic.Bool
}

func newLookupFixture(t *testing.T) *lookupFixture {
	t.Helper()
	f := &lookupFixture{sessionFixture: newSessionFixture(t)}
	f.templateHREF.Store("/api/vAppTemplate/1")
	f.g.Catalog, f.g.Template, f.g.Network, f.g.StorageProfile = "catalog", "template", "network", "fast"
	f.handle = func(w http.ResponseWriter, r *http.Request) bool {
		base := "http://" + r.Host
		if r.URL.Path == "/api/vdc/1/action/composeVApp" {
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprint(w, `<Error majorErrorCode="400" message="Unable to perform this action"/>`)
			return true
		}
		f.lookups.Add(1)
		switch {
		case r.URL.Path == "/api/query" && strings.Contains(r.URL.RawQuery, "type=catalog"):
			fmt.Fprintf(w, `<QueryResultRecords total="1" page="1" pageSize="128"><CatalogRecord name="catalog" href="%s/api/catalog/1"/></QueryResultRecords>`, base)
		case r.URL.Path == "/api/catalog/1":
			fmt.Fprintf(w, `<Catalog name="catalog" href="%s/api/catalog/1"><CatalogItems><CatalogItem name="template" type="application/vnd.vmware.vcloud.catalogItem+xml" href="%s/api/catalogItem/1"/></CatalogItems></Catalog>`, base, base)
		case r.URL.Path == "/api/catalogItem/1":
			fmt.Fprintf(w, `<CatalogItem name="template" href="%s/api/catalogItem/1"><Entity href="%s%s"/></CatalogItem>`, base, base, f.templateHREF.Load())
		case strings.HasPrefix(r.URL.Path, "/api/vAppTemplate/"):
			f.templateReads.Add(1)
			status := 8
			if f.failTemplate.Load() {
				status = 0
			}
			fmt.Fprintf(w, `<VAppTemplate name="template" status="%d" href="%s%s"/>`, status, base, r.URL.Path)
		case r.URL.Path == "/api/network/1":
			fmt.Fprintf(w, `<OrgVdcNetwork name="network" href="%s/api/network/1"/>`, base)
		case r.URL.Path == "/api/vdc/1":
			fmt.Fprintf(w, `<Vdc name="vdc" href="%s/api/vdc/1"><AvailableNetworks><Network name="network" href="%s/api/network/1"/></AvailableNetworks>`+
				`<VdcStorageProfiles><VdcStorageProfile name="fast" href="%s/api/storage/1"/></VdcStorageProfiles>`+
				`<DefaultComputePolicy id="urn:vcloud:vdcComputePolicy:1" name="default"/></Vdc>`, base, base, base)
		case strings.Contains(r.URL.Path, "/vdcComputePolicies/"):
			if f.failPolicy.Load() {
				w.WriteHeader(http.StatusBadRequest)
				fmt.Fprint(w, `{"message":"Unable to perform this action"}`)
				return true
			}
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"id":"urn:vcloud:vdcComputePolicy:1","name":"default"}`)
		default:
			return false
		}
		return true
	}
	return f
}

func (f *lookupFixture) get(t *testing.T) *createTargets {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	targets, err := f.g.getCreateTargets(ctx)
	require.NoError(t, err)
	return targets
}

func TestLookups_ReusedByNextCreate(t *testing.T) {
	f := newLookupFixture(t)
	first := f.get(t)
	require.Equal(t, "template", first.template.VAppTemplate.Name)
	require.Equal(t, "network", first.network.Name)
	require.True(t, strings.HasSuffix(first.storageProfile.HREF, "/api/storage/1"))
	require.Equal(t, "default", first.computePolicy.Name)
	before := f.lookups.Load()

	second := f.get(t)
	require.Equal(t, before, f.lookups.Load(), "a second create must not ask vCD again")
	require.Equal(t, first.template.VAppTemplate.HREF, second.template.VAppTemplate.HREF)
}

func TestLookups_ConcurrentCreatesShareOne(t *testing.T) {
	f := newLookupFixture(t)
	var wg sync.WaitGroup
	for range 6 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			targets, err := f.g.getCreateTargets(context.Background())
			if err != nil {
				t.Error(err)
				return
			}
			// The SDK refreshes the VDC in place, so creates must not share it.
			if err := targets.vdc.Refresh(); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	require.Equal(t, int32(1), f.templateReads.Load())
}

func TestLookups_ExpireSoNewTemplatesAreFound(t *testing.T) {
	f := newLookupFixture(t)
	f.get(t)
	f.templateHREF.Store("/api/vAppTemplate/2")
	require.True(t, strings.HasSuffix(f.get(t).template.VAppTemplate.HREF, "/1"))

	f.g.lookups.fetchedAt = time.Now().Add(-lookupCacheTTL - time.Second)
	require.True(t, strings.HasSuffix(f.get(t).template.VAppTemplate.HREF, "/2"))
}

func TestLookups_ForgottenAfterFailedCreate(t *testing.T) {
	f := newLookupFixture(t)
	f.get(t)
	f.templateHREF.Store("/api/vAppTemplate/2")

	_, err := f.g.createInstance(context.Background())
	require.ErrorContains(t, err, "Unable to perform this action")
	require.True(t, strings.HasSuffix(f.get(t).template.VAppTemplate.HREF, "/2"), "the retry must see the replaced template")
}

func TestLookups_LateFailureKeepsNewerResult(t *testing.T) {
	f := newLookupFixture(t)
	old := f.get(t)
	f.g.forgetCreateTargets(old)
	f.get(t)
	before := f.lookups.Load()

	f.g.forgetCreateTargets(old)
	f.get(t)
	require.Equal(t, before, f.lookups.Load())
}

func TestLookups_FailuresAreNotKept(t *testing.T) {
	f := newLookupFixture(t)
	f.failTemplate.Store(true)
	_, err := f.g.getCreateTargets(context.Background())
	require.ErrorIs(t, err, errTemplateNotReady)

	f.failTemplate.Store(false)
	f.failPolicy.Store(true)
	require.Nil(t, f.get(t).computePolicy, "vCD's default policy is used when it cannot be read")

	f.failPolicy.Store(false)
	require.NotNil(t, f.get(t).computePolicy, "a failed policy read must be tried again")
}
