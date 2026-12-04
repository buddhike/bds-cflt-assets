import {useCallback, useEffect, useState} from 'react';
import {api, errorText, Resource} from '../api';
import {Icon} from './Icon';
import {Notice} from './Notice';

/**
 * The only address a link may go to. The server builds every URL, but the page does not trust it
 * blindly: a link is rendered only for an address in the Confluent Cloud console, so nothing else
 * (a `javascript:` address, another site) can become one.
 */
const CONSOLE_PREFIX = 'https://confluent.cloud/';

/** groups keeps the server's order, in which a group's first resource decides where the group goes. */
function groups(rows: Resource[]): {name: string; rows: Resource[]}[] {
  const out: {name: string; rows: Resource[]}[] = [];
  for (const r of rows) {
    let g = out.find((x) => x.name === r.group);
    if (!g) {
      g = {name: r.group, rows: []};
      out.push(g);
    }
    g.rows.push(r);
  }
  return out;
}

/**
 * ResourcesPanel lists what this demo made in Confluent Cloud, each with a link into the
 * console. Confluent does not document its console addresses, so a link the demo has not
 * checked against a live console says so beside it.
 */
export function ResourcesPanel() {
  const [rows, setRows] = useState<Resource[] | null>(null);
  const [error, setError] = useState('');

  const load = useCallback(async () => {
    setError('');
    try {
      setRows(await api.resources());
    } catch (err) {
      setError(errorText(err));
    }
  }, []);
  useEffect(() => { load(); }, [load]);

  const unverified = rows?.some((r) => !r.verified) ?? false;

  return (
    <section className="pane" aria-labelledby="resources-title" data-tour="resources-list">
      <div className="panel-head">
        <h2 id="resources-title">Resources</h2>
        <span className="tag">Confluent Cloud</span>
      </div>
      <p className="muted small">
        What this demo created in Confluent Cloud. Each link opens the console in a new tab; sign in there with the account that launched the demo.
      </p>

      {unverified && (
        <Notice tone="warn" title="Some links are not checked yet.">
          Confluent does not publish the addresses of its console pages. A link marked Unverified follows the usual pattern but has not been opened
          against a live console, so it may land on a nearby page. If it does, start from the environment link and navigate from there.
        </Notice>
      )}
      {error && (
        <Notice tone="danger" alert title="Could not load the resources.">
          {error} <button className="link" onClick={load}>Try again</button>
        </Notice>
      )}
      {!rows && !error && <p className="small faint">Loading…</p>}
      {rows && rows.length === 0 && <p className="small faint">Nothing to show yet.</p>}

      {rows && groups(rows).map((g, i) => (
        <div key={g.name}>
          <h3 className="small-head" id={`res-group-${i}`}>{g.name}</h3>
          <ul className="list" aria-labelledby={`res-group-${i}`}>
            {g.rows.map((r) => (
              <li className="list-row" key={`${r.kind}/${r.name}`}>
                <span className="list-lead">
                  {r.verified ? <span className="pill ok">Verified</span> : <span className="pill warn">Unverified</span>}
                </span>
                <div className="list-main">
                  <span className="list-title">{r.name}</span>
                  <span className="list-desc">{r.description}</span>
                </div>
                <div className="list-actions">
                  {r.url.startsWith(CONSOLE_PREFIX) ? (
                    <a
                      className="button quiet sm"
                      href={r.url}
                      target="_blank"
                      rel="noopener noreferrer"
                      aria-label={`Open ${r.name} in Confluent Cloud, in a new tab${r.verified ? '' : ' (unverified link)'}`}
                    >
                      Open <Icon name="external"/>
                    </a>
                  ) : (
                    <span className="small faint">No link</span>
                  )}
                </div>
              </li>
            ))}
          </ul>
        </div>
      ))}
    </section>
  );
}
