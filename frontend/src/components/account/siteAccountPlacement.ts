export type SiteAccountPlacement = 'primary' | 'secondary' | 'both'

export function readSiteAccountPlacement(extra?: Record<string, unknown> | null): SiteAccountPlacement {
  if (extra?.site_secondary_enabled !== true) return 'primary'
  return extra.site_primary_disabled === true ? 'secondary' : 'both'
}

export function siteAccountPlacementExtra(placement: SiteAccountPlacement) {
  return {
    site_secondary_enabled: placement !== 'primary',
    site_primary_disabled: placement === 'secondary'
  }
}
