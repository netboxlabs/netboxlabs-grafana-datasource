import type { PanelEditPage } from '@grafana/plugin-e2e';
import type { Page, Response } from '@playwright/test';

type GotoPanelEditPage = (args: { dashboard: { uid: string }; id: string }) => Promise<PanelEditPage>;

// Opens a panel in the editor and returns the response to the query the editor
// runs as it opens.
//
// Not plugin-e2e's refreshPanel: it gives the run button two seconds to read
// "Refresh", but while the editor's own first query runs the button reads
// "Cancel". refreshPanel then falls back to a control current Grafana doesn't
// have, and the test times out. A SQL-expression panel's first query often
// takes longer than two seconds on a CI runner.
export async function openPanelEditor(
  page: Page,
  gotoPanelEditPage: GotoPanelEditPage,
  dashboard: { uid: string },
  id: string
): Promise<{ panelEditPage: PanelEditPage; response: Response }> {
  const query = page.waitForResponse((res) => {
    const headers = res.request().headers();
    return (
      res.url().includes('/api/ds/query') &&
      headers['x-dashboard-uid'] === dashboard.uid &&
      headers['x-panel-id'] === id
    );
  });
  const panelEditPage = await gotoPanelEditPage({ dashboard, id });
  return { panelEditPage, response: await query };
}
