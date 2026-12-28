import { DataSource } from './datasource';

// Grafana 12.3 to 13.0: DataSourceWithBackend's constructor ends at
// DataSourceApi's, which keeps the name, uid and type but not the settings
// themselves. 13.1 added `this.datasourceInstanceSettings = instanceSettings`.
jest.mock('@grafana/runtime', () => {
  const actual = jest.requireActual('@grafana/runtime');
  const { DataSourceApi } = jest.requireActual('@grafana/data');
  class DataSourceWithBackend extends DataSourceApi {}
  return { ...actual, DataSourceWithBackend };
});

describe('DataSource settings', () => {
  // The query editor reads the datasource's settings to know what it may
  // offer: with fast paging on, Sort by is locked. Without them it fell back to
  // a datasource with no settings at all, on every Grafana before 13.1.
  it('keeps its settings on a Grafana whose runtime does not', () => {
    const ds = new DataSource({
      id: 1,
      uid: 'nb',
      type: 'netboxlabs-netbox-datasource',
      name: 'NetBox',
      meta: {},
      jsonData: { fastPagingNoTotals: true },
      access: 'proxy',
      readOnly: false,
    } as any);
    expect(ds.datasourceInstanceSettings?.jsonData?.fastPagingNoTotals).toBe(true);
  });
});
