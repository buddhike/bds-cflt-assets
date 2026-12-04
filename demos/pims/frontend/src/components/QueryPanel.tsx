import {useCallback, useEffect, useMemo, useRef, useState} from 'react';
import {api, errorText, QueryInfo, QueryResult} from '../api';
import {useResize} from '../useResize';
import {renderSql, SAMPLE_QUERIES} from '../sampleQueries';
import {fmtDuration} from './LatencyChart';
import {QueryCarousel} from './QueryCarousel';
import {qualifiedName, SchemaHelper} from './SchemaHelper';
import {SqlEditor, SqlEditorHandle} from './SqlEditor';

const IS_MAC = /Mac|iPhone|iPad/.test(navigator.userAgent);
const RUN_KEYS = IS_MAC ? '⌘↵' : 'Ctrl+Enter';
const NUMBER = /^-?\d+(\.\d+)?([eE][+-]?\d+)?$/;

/** useElapsed counts the whole seconds since `active` became true, so a long run shows it is alive. */
function useElapsed(active: boolean): number {
  const [secs, setSecs] = useState(0);
  useEffect(() => {
    if (!active) return;
    const start = Date.now();
    setSecs(0);
    const id = setInterval(() => setSecs(Math.floor((Date.now() - start) / 1000)), 1000);
    return () => clearInterval(id);
  }, [active]);
  return secs;
}

/**
 * The hook that puts SQL in the editor from outside the panel, since there is no API for it: dispatch
 * this event on `window` with `detail: {sql}`. The SQL may use the ready-made queries' `{patients}`,
 * `{appointments}` and `{visits}` placeholders, which are filled in with this session's table
 * names. The editor then holds it as the operator's own text (a change of table names no longer
 * replaces it) and nothing runs until they press Run. The guided tour uses it (see ../tour.ts).
 */
export const SET_QUERY_EVENT = 'pims:set-query';

const SCHEMA_OPEN_KEY = 'pims.schema.open';

/** useSchemaOpen remembers whether the schema helper is showing; it starts open. */
function useSchemaOpen(): [boolean, (open: boolean) => void] {
  const [open, setOpen] = useState(() => {
    try {
      return localStorage.getItem(SCHEMA_OPEN_KEY) !== 'false';
    } catch {
      return true;
    }
  });
  return [open, (o) => {
    setOpen(o);
    try {
      localStorage.setItem(SCHEMA_OPEN_KEY, String(o));
    } catch {
      // A blocked store just forgets the choice.
    }
  }];
}

interface Props {
  info: QueryInfo;
  ready: boolean;
  /** Whether this page is the one showing, which is when the carousel answers the arrow keys. */
  active: boolean;
}

export function QueryPanel({info, ready, active}: Props) {
  // The carousel's query, with the table names this session's catalog gives them.
  const [pick, setPick] = useState(0);
  const sqlFor = useCallback(
    (i: number) => renderSql(SAMPLE_QUERIES[i].sql, (t) => qualifiedName(info, t)),
    [info.catalog, info.namespace],
  );
  const [text, setText] = useState(() => sqlFor(0));
  const [selected, setSelected] = useState('');
  // Once the operator has typed, a change of table names no longer replaces their text. Choosing
  // another query from the carousel still does.
  const [edited, setEdited] = useState(false);
  const [running, setRunning] = useState(false);
  const [result, setResult] = useState<QueryResult | null>(null);
  const [error, setError] = useState('');
  const [schemaOpen, setSchemaOpen] = useSchemaOpen();
  const elapsed = useElapsed(running);
  const editor = useRef<SqlEditorHandle>(null);
  const main = useRef<HTMLDivElement>(null);
  const carousel = useRef<HTMLDivElement>(null);
  // The editor takes the height the operator drags it to; the results get the rest.
  const split = useResize({
    axis: 'y',
    // Tall enough for the longest ready-made query, which is 11 lines.
    initial: 250,
    min: 80,
    max: () => Math.max(80, (main.current?.clientHeight ?? 600) - (carousel.current?.offsetHeight ?? 0) - 120),
    storageKey: 'pims.query.editor',
  });

  useEffect(() => {
    if (!edited) setText(sqlFor(pick));
  }, [sqlFor, pick, edited]);

  useEffect(() => {
    const onSetQuery = (e: Event) => {
      const sql = (e as CustomEvent<{sql?: unknown}>).detail?.sql;
      if (typeof sql !== 'string' || sql.trim() === '') return;
      setText(renderSql(sql, (t) => qualifiedName(info, t)));
      setEdited(true);
    };
    window.addEventListener(SET_QUERY_EVENT, onSetQuery);
    return () => window.removeEventListener(SET_QUERY_EVENT, onSetQuery);
  }, [info.catalog, info.namespace]);

  function choose(i: number) {
    setPick(i);
    setEdited(false);
    // In the same update, so the description and the SQL beside it never disagree.
    setText(sqlFor(i));
  }

  // The selection is what runs when there is one, as in most SQL editors.
  const toRun = selected.trim() ? selected : text;
  const canRun = ready && !running && toRun.trim() !== '';

  async function run() {
    if (!canRun) return;
    setRunning(true);
    setError('');
    try {
      setResult(await api.runQuery(toRun));
    } catch (err) {
      setResult(null);
      setError(errorText(err));
    } finally {
      setRunning(false);
    }
  }

  const tables = info.tables ?? [];
  return (
    <section className="query" aria-labelledby="query-title">
      <header className="query-head">
        <h2 id="query-title">DuckDB</h2>
        <span className="small faint query-note">
          {ready ? 'Runs in the DuckDB container, in a fresh session each time.' : 'Set up the demo to run queries.'}
        </span>
        <div className="head-actions">
          <span className="small faint query-keys">{RUN_KEYS} to run</span>
          <button aria-pressed={schemaOpen} aria-controls="schema-panel" onClick={() => setSchemaOpen(!schemaOpen)}>
            Tables
          </button>
          <button className="primary" disabled={!canRun} onClick={run} title={ready ? undefined : 'Set up the demo first'} data-tour="query-run">
            {running ? `Running… ${elapsed}s` : selected.trim() ? 'Run selection' : 'Run'}
          </button>
        </div>
      </header>

      <div className="query-body">
        <div className="query-main" ref={main}>
          <div className="query-pick" ref={carousel}>
            <QueryCarousel queries={SAMPLE_QUERIES} index={pick} onChange={choose} active={active}/>
          </div>
          <div className="query-editor" style={{height: split.size}} data-tour="query-editor">
            <SqlEditor
              handle={editor}
              value={text}
              onChange={(t) => { setText(t); setEdited(true); }}
              onSelect={setSelected}
              onRun={run}
              placeholderText="Write a DuckDB query"
            />
          </div>
          <div
            className={split.dragging ? 'resizer resizer-h is-dragging' : 'resizer resizer-h'}
            aria-label="Resize the editor"
            {...split.handleProps}
          />

          <div className="query-output">
            {error && <p className="text-danger query-error" role="alert">{error}</p>}
            {result && <QueryResults result={result}/>}
            {!error && !result && (
              <p className="small faint query-empty">
                {info.catalog && info.namespace
                  ? <>The Tableflow tables are attached as <code>{info.catalog}."{info.namespace}".&lt;table&gt;</code>
                    {tables.length > 0 && <>: {tables.map((t, i) => <span key={t}>{i > 0 && ', '}<code>{t}</code></span>)}</>}.
                    {' '}Pick a query above and run it, or write your own.</>
                  : <>Tableflow tables appear here once Tableflow is enabled.</>}
              </p>
            )}
          </div>
        </div>

        {schemaOpen && (
          <div id="schema-panel" className="query-schema">
            <SchemaHelper info={info} onInsert={(t) => editor.current?.insert(t)}/>
          </div>
        )}
      </div>
    </section>
  );
}

function QueryResults({result}: {result: QueryResult}) {
  const {columns, rows, totalRows, elapsedMs} = result;
  // A column is numeric, and right-aligned, when every value in it is.
  const numeric = useMemo(
    () => columns.map((_, c) => rows.some((r) => r[c] !== null) && rows.every((r) => r[c] === null || NUMBER.test(r[c]!))),
    [columns, rows],
  );
  const shown = rows.length;
  return (
    <div className="query-result">
      <p className="small faint query-status" role="status">
        {totalRows === 0
          ? 'No rows returned'
          : `${shown === totalRows ? totalRows.toLocaleString() : `First ${shown.toLocaleString()} of ${totalRows.toLocaleString()}`} ${totalRows === 1 ? 'row' : 'rows'}`}
        {' · '}{fmtDuration(elapsedMs)}
        {shown < totalRows && ' · Add a LIMIT or a WHERE to see the rest'}
      </p>
      {columns.length > 0 && (
        <div className="table-box query-table" tabIndex={0} role="region" aria-label="Query results">
          <table className="data query-grid">
            <thead>
              <tr>{columns.map((c, i) => <th key={i} className={numeric[i] ? 'num' : undefined}>{c}</th>)}</tr>
            </thead>
            <tbody>
              {rows.map((row, r) => (
                <tr key={r}>
                  {row.map((cell, c) => cell === null
                    ? <td key={c} className={numeric[c] ? 'null num' : 'null'}>NULL</td>
                    : <td key={c} className={numeric[c] ? 'num' : undefined} title={cell.length > 40 ? cell : undefined}>{cell}</td>)}
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      )}
    </div>
  );
}
