import { CoreApp, DataSourceInstanceSettings, MetricFindValue, ScopedVars } from '@grafana/data';
import { DataSourceWithBackend, getTemplateSrv, type BackendSrvRequest } from '@grafana/runtime';

import {
  DEFAULT_QUERY,
  FieldOption,
  FilterField,
  FilterRow,
  NetBoxDataSourceOptions,
  NetBoxQuery,
  NetBoxVariableQuery,
  ObjectTypeOption,
  emitsParam,
} from './types';
import { NetBoxVariableSupport } from './variables';
import { AnnotationQueryEditor } from './components/AnnotationQueryEditor';

// The backend's messages for the branch list NetBox doesn't serve
// (queryErrorMessage, pkg/plugin), which the branch variable reads as
// "branching isn't installed" when the backend sends no classification:
// NetBox's API index not listing it, or, when the index can't say, NetBox's
// 404. Matched whole: other messages echo the user's filter names, which may
// hold "404".
const NO_BRANCHING_MESSAGES = [
  'NetBox has no object type "plugins/branching/branches": its API doesn\'t list it. Pick one from the Object type list.',
  'This object type was not found in NetBox (HTTP 404).',
];

/**
 * Builds the NetBoxQuery sent for an annotation query from the annotation's target.
 * Exported standalone (rather than kept as a constructor closure) so it can be unit-tested
 * directly. `branch` is carried raw here — DataSourceWithBackend.query() runs
 * applyTemplateVariables (which interpolates it) on annotation targets before dispatch.
 */
export function prepareAnnotationQuery(anno: any): NetBoxQuery {
  const target: Partial<NetBoxQuery> = anno?.target ?? {};
  return {
    refId: target.refId || 'Annotation',
    queryType: 'annotations',
    objectTypes: target.objectTypes ?? [],
    limit: target.limit,
    branch: target.branch,
    scopeType: target.scopeType,
    scope: target.scope,
    scopeMatch: target.scopeMatch,
    actions: target.actions,
    changedFields: target.changedFields,
    journal: target.journal,
    includeDescendants: target.includeDescendants,
  };
}

/**
 * Formats a variable's value(s) for an annotation scope. The backend splits the
 * scope on commas, and a NetBox name or cid can hold one ("Acme, West"), so each
 * value has its backslashes and commas escaped ("\\" and "\,") and the values
 * are joined with plain commas. Typed text outside a variable isn't formatted:
 * there a comma separates, and "\," is a literal one.
 */
export function scopeFormat(value: unknown): string {
  const values = Array.isArray(value) ? value : [value];
  return values
    .map((v) =>
      String(v ?? '')
        .replace(/\\/g, '\\\\')
        .replace(/,/g, '\\,')
    )
    .join(',');
}

export class DataSource extends DataSourceWithBackend<NetBoxQuery, NetBoxDataSourceOptions> {
  constructor(instanceSettings: DataSourceInstanceSettings<NetBoxDataSourceOptions>) {
    super(instanceSettings);
    // Grafana sets this itself from 13.1; 12.3 to 13.0 never do, and the query
    // editor reads the settings from here to know what it may offer.
    this.datasourceInstanceSettings = instanceSettings;

    // Query-driven dashboard variables (device/site/role/tenant dropdowns).
    this.variables = new NetBoxVariableSupport(this);

    // Annotations from the NetBox change log. The backend returns frames whose
    // fields follow Grafana's time/title/text/tags convention.
    this.annotations = {
      QueryEditor: AnnotationQueryEditor,
      prepareQuery: prepareAnnotationQuery,
    };
  }

  getDefaultQuery(_: CoreApp): Partial<NetBoxQuery> {
    return DEFAULT_QUERY;
  }

  /** Skip executing incomplete queries (saves a backend round trip). */
  filterQuery(query: NetBoxQuery): boolean {
    switch (query.queryType) {
      case 'annotations':
      case 'topology':
      case 'topology-edges':
        // Both topology shapes scope themselves with filters rather than an
        // object type, so requiring one would drop every newly created query
        // before it reached the backend.
        return true;
      case 'ip-enrichment':
        // A scope query has no IPs by construction, and runs once it has a
        // filter row with a field: with none it would list the whole
        // ipam/ip-addresses table on every refresh of a half-built query.
        if (query.ipSource === 'scope') {
          return (query.filters ?? []).some((f) => !!f.field && emitsParam(f));
        }
        return !!query.ips && query.ips.trim().length > 0;
      default:
        return !!query.objectType;
    }
  }

  /** Interpolate dashboard variables into filter values before querying. */
  applyTemplateVariables(query: NetBoxQuery, scopedVars: ScopedVars): NetBoxQuery {
    const srv = getTemplateSrv();
    const filters = (query.filters ?? []).map((f) => ({
      ...f,
      // 'csv' so multi-value variables become comma-joined OR filters, which the
      // backend expands into repeated NetBox query params.
      value: srv.replace(f.value ?? '', scopedVars, 'csv'),
    }));
    // A provisioned dashboard can carry "scope": null, which is no scope too, or
    // a bare id such as "scope": 17, which is read as its string.
    const rawScope = query.scope == null ? undefined : String(query.scope);
    const scoped =
      rawScope === undefined
        ? {}
        : {
            // scopeFormat so a multi-value variable reaches the backend comma-joined
            // (the default format is the glob `{a,b}`), with any comma inside a value
            // escaped. scopeSet comes from the RAW value so an empty variable is
            // distinguishable from no scope at all.
            scope: srv.replace(rawScope, scopedVars, scopeFormat),
            scopeSet: rawScope.trim() !== '',
          };
    // csv so a multi-value variable arrives comma-joined. scopeTypeSet comes from
    // the RAW type, so an empty variable is told from a type never configured.
    const rawScopeType = query.scopeType == null ? undefined : String(query.scopeType);
    const scopedType =
      rawScopeType === undefined
        ? {}
        : { scopeType: srv.replace(rawScopeType, scopedVars, 'csv'), scopeTypeSet: rawScopeType.trim() !== '' };
    // One entry may be a multi-value variable: expand, split, trim and dedupe.
    const expand = (list?: string[]) => {
      if (list === undefined) {
        return undefined;
      }
      const out = [
        ...new Set(
          list
            .flatMap((e) => srv.replace(e, scopedVars, 'csv').split(','))
            .map((e) => e.trim())
            .filter(Boolean)
        ),
      ];
      return out.length ? out : undefined;
    };
    return {
      ...query,
      ...scoped,
      ...scopedType,
      actions: expand(query.actions),
      changedFields: expand(query.changedFields),
      filters,
      ips: query.ips === undefined ? undefined : srv.replace(query.ips, scopedVars, 'csv'),
      branch: query.branch === undefined ? undefined : srv.replace(query.branch, scopedVars),
    };
  }

  // --- Resource helpers (backed by the Go CallResource router) ---

  getObjectTypes(): Promise<ObjectTypeOption[]> {
    return this.getResource('object-types');
  }

  getFields(objectType: string, branch?: string): Promise<FieldOption[]> {
    return this.getResource('fields', { type: objectType, ...(branch ? { branch } : {}) });
  }

  getFieldValues(objectType: string, field: string, q = '', branch?: string): Promise<string[]> {
    return this.getResource('field-values', { type: objectType, field, q, ...(branch ? { branch } : {}) });
  }

  getFilterFields(objectType: string, branch?: string): Promise<FilterField[]> {
    return this.getResource('filter-fields', { type: objectType, ...(branch ? { branch } : {}) });
  }

  /**
   * Reports whether the netbox-branching plugin is installed on the connected
   * NetBox. Backed by the /branching resource, which always answers 200 with
   * {installed} and fails open (installed:true) on an inconclusive upstream
   * probe. showErrorAlert:false so a backend/plugin hiccup can't pop a global
   * toast; a malformed/missing response also defaults to enabled (fail open).
   */
  getBranchingInstalled(): Promise<boolean> {
    return this.getResource<{ installed?: boolean }>('branching', undefined, { showErrorAlert: false }).then(
      (r) => r?.installed ?? true
    );
  }

  runResourceQuery(
    body: {
      objectType: string;
      filters?: FilterRow[];
      fields?: string[];
      limit?: number;
      branch?: string;
    },
    options?: Partial<BackendSrvRequest>
  ): Promise<{ columns: string[]; rows: Array<Record<string, unknown>>; warnings?: string[]; total?: number }> {
    return this.postResource('query', body, options);
  }

  /** Populate a dashboard variable from a NetBox object field. */
  async metricFindQuery(query: NetBoxVariableQuery, options?: { scopedVars?: ScopedVars }): Promise<MetricFindValue[]> {
    if (!query?.objectType) {
      return [];
    }
    const srv = getTemplateSrv();
    const filters = (query.filters ?? []).map((f) => ({
      ...f,
      value: srv.replace(f.value ?? '', options?.scopedVars, 'csv'),
    }));
    const valueField = query.valueField || 'name';
    const textField = query.textField || valueField;
    const fields = Array.from(new Set([valueField, textField]));
    const branch = query.branch ? srv.replace(query.branch, options?.scopedVars) : undefined;

    // The branch selector always offers "main" (the default branch, sent as no
    // X-NetBox-Branch header). Prepend it so a picker can switch back to main,
    // and so the variable still yields "main" when netbox-branching isn't
    // installed (the branches endpoint 404s below — degrade to just "main"
    // instead of breaking the dashboard).
    const isBranches = query.objectType === 'plugins/branching/branches';
    const out: MetricFindValue[] = isBranches ? [{ text: 'main', value: 'main' }] : [];

    // In replica-cache mode the list stops at "main", and does NOT depend on
    // the endpoint being absent. The cache mirrors the main dataset only and
    // refuses a branch-scoped query outright — so if it happens to replicate
    // the branches table (its discovery accepts plugin paths), every schema it
    // listed would be an option that breaks every panel selecting it. Offering
    // only the one that works is the honest list, not a degraded one.
    if (isBranches && this.datasourceInstanceSettings?.jsonData?.mode === 'replica-cache') {
      return out;
    }

    let res: { columns: string[]; rows: Array<Record<string, unknown>>; warnings?: string[]; total?: number };
    try {
      // For the branch probe, suppress Grafana's default error toast: on a NetBox
      // without netbox-branching the branches endpoint 404s, which is expected and
      // handled below (degrade to "main"). Without this, that expected 404 pops a
      // toast on every variable refresh and won't clear. Other variables keep their
      // error alerts; a genuine branch-list outage still rethrows (surfacing inline
      // on the variable rather than as a recurring global toast).
      res = await this.runResourceQuery(
        { objectType: query.objectType, filters, fields, limit: 1000, branch },
        isBranches ? { showErrorAlert: false } : undefined
      );
    } catch (err) {
      // Degrade the branch variable to a "main"-only list ONLY when the branches
      // endpoint isn't there. Any other failure (auth, 5xx, network, a refused
      // filter) is rethrown so the outage/misconfig surfaces instead of being
      // hidden behind main.
      //
      // The backend sends its classification alongside the message, which is
      // what this reads first. Matching the prose was a contract nobody
      // declared: the same condition reads "not found" from NetBox and "Replica
      // cache has no object type ..." from the cache, so the fallback stopped
      // working the moment a second provider existed — a dashboard with a branch
      // variable threw on refresh instead of degrading. No NetBox API at the
      // datasource's URL is classified apart (api-missing): a wrong URL hidden
      // behind main would look fine. For a backend that sends no kind, only its
      // whole messages count (NO_BRANCHING_MESSAGES): a refused filter names the
      // filter as written, which may hold "404".
      const data = (err as { data?: { error?: string; kind?: string } })?.data;
      const kind = data?.kind ?? '';
      const detail = String(data?.error ?? (err as Error)?.message ?? '');
      const missing = kind === 'not-found' || kind === 'unknown-object-type' || NO_BRANCHING_MESSAGES.includes(detail);
      if (isBranches && missing) {
        return out;
      }
      throw err;
    }

    // A degraded result is not a shorter list, it is a DIFFERENT one. The
    // backend already says so — Result.Warnings is in this response body — and
    // ignoring it here meant a lookup that could not read some of its site
    // names produced a variable missing those options, which then silently
    // rescoped every panel that depends on it. There is no warning surface on a
    // Grafana variable, so the honest rendering is the error: a visible one on
    // the variable beats an invisible filter on the whole dashboard.
    //
    // Replica-cache mode only, as the count check below is: NetBox mode lists
    // what it read, as every released version has, and a NetBox-mode variable
    // whose read carries a warning lists today.
    const replicaCache = this.datasourceInstanceSettings?.jsonData?.mode === 'replica-cache';
    if (res.warnings?.length && replicaCache) {
      throw new Error(
        `Replica cache returned an incomplete list for this variable, so some options would be missing: ${res.warnings.join(' ')}`
      );
    }

    // Rows that do not cover the match count mean we did not read every object,
    // and therefore cannot claim to have seen every distinct value. Measured on
    // a 6.8M-device instance: a `site` variable over devices reads the first
    // 1,000 devices and finds ONE distinct site, out of 4,030 that exist —
    // every panel scoped by it would then show a single site while looking like
    // the whole estate. Total counts matching objects rather than options, so
    // it cannot say the list IS short; it can only say we are not entitled to
    // call it complete, which is the part that matters.
    //
    // The message says what to do, because the fix is usually to ask the object
    // type that owns the field instead of deriving it from a larger one.
    //
    // Replica-cache mode only. NetBox mode lists what it read, as every
    // released version has: a variable past 1,000 matches there (device names
    // on a 1,500-device NetBox) is in use today, and refusing it would break
    // those dashboards on upgrade.
    const total = res.total ?? 0;
    const rows = res.rows ?? [];
    if (total > rows.length && replicaCache) {
      throw new Error(
        `This variable read ${rows.length.toLocaleString()} of ${total.toLocaleString()} matching ${
          query.objectType
        }, so its options may be missing values. Query the object type that owns this field directly, or add filters to bring the match count under the limit.`
      );
    }

    const seen = new Set<string>(isBranches ? ['main'] : []);
    for (const row of res.rows ?? []) {
      const value = String(row[valueField] ?? '');
      if (!value || seen.has(value)) {
        continue;
      }
      seen.add(value);
      const label = String(row[textField] ?? value);
      // Branch names are NOT unique in NetBox, so show "name (schema_id)" to
      // disambiguate same-named branches (the schema id is the value sent).
      out.push({ text: isBranches ? `${label} (${value})` : label, value });
    }
    return out;
  }
}
