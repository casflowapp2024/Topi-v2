import { useCallback, useEffect, useId, useMemo, useState } from 'react';
import { ArrowLeftIcon, CheckCircleIcon, ExclamationTriangleIcon } from '@heroicons/react/20/solid';
import Sheet from '../ui/Sheet';
import Button from '../ui/Button';
import { formatMoney } from '../helpers';
import {
  getEmailReviews, createEmailReview, getEmailReview, applyEmailReview, discardEmailReview,
} from '../../apiCalls/emailReviews';
import { fmtInt, fmtDateTime } from './AdminUi';

export const REVIEW_STATUS = {
  reading: 'Leyendo',
  ready: 'Por decidir',
  applying: 'Incorporando',
  applied: 'Incorporada',
  discarded: 'Descartada',
  failed: 'Falló',
  expired: 'Vencida',
};

const ERRORS = {
  400: 'Revisa el rango (desde ≤ hasta ≤ hoy, máximo de días) y la nota de consentimiento.',
  409: 'Esta lectura ya no espera una decisión. Vuelve a la lista.',
  422: 'Ninguna de esas cuentas se puede leer ahora (conexión caída o sin remitente).',
  default: 'No se pudo. Inténtalo otra vez.',
};
const errorText = (err) => ERRORS[err?.response?.status] || ERRORS.default;

const POLL_MS = 3000;
const dayFmt = new Intl.DateTimeFormat('es-CO', { day: 'numeric', month: 'short', year: 'numeric', timeZone: 'UTC' });
const fmtDayOnly = (day) => (day ? dayFmt.format(new Date(`${day}T00:00:00Z`)) : '—');
export const fmtRange = (from, to) => (from === to ? fmtDayOnly(from) : `${fmtDayOnly(from)} – ${fmtDayOnly(to)}`);

/** Resta días a un YYYY-MM-DD sin pasar por la zona del navegador. */
export const shiftDay = (day, days) => {
  const d = new Date(`${day}T00:00:00Z`);
  d.setUTCDate(d.getUTCDate() + days);
  return d.toISOString().slice(0, 10);
};

/** Por defecto se marcan los nuevos; lo que ya existe o no tiene cuenta no se puede incorporar. */
export const selectable = (item) => item.state === 'new';

const StatusPill = ({ status }) => {
  const tone = {
    ready: 'bg-topi-50 text-topi-600 dark:bg-topi-500/15 dark:text-topi-200',
    applied: 'bg-status-ok-soft text-money-in dark:bg-emerald-500/15 dark:text-money-in-dark',
    failed: 'bg-red-50 text-status-crit-text dark:bg-red-500/15 dark:text-red-300',
  }[status] || 'bg-gray-100 text-gray-700 dark:bg-gray-700 dark:text-gray-200';
  return <span className={`inline-flex px-2 h-6 items-center rounded-full text-xs font-semibold ${tone}`}>{REVIEW_STATUS[status] || status}</span>;
};

/** Conteos de una lectura en una línea. */
export const ReadSummary = ({ review, items }) => {
  const counts = useMemo(() => {
    const c = { new: 0, exists: 0, no_account: 0 };
    (items || []).forEach((i) => { c[i.state] = (c[i.state] || 0) + 1; });
    return c;
  }, [items]);
  const movements = (items || []).length;
  return (
    <div className="flex flex-col gap-1 text-sm">
      <p>
        Se listaron <strong>{fmtInt(review.listed)}</strong> correos de {fmtRange(review.from, review.to)}
        {review.skipped_seen > 0 && <> · {fmtInt(review.skipped_seen)} ya se habían leído antes{review.reprocess ? '' : ' (no se releyeron)'}</>}
        {' '}· {fmtInt(review.extracted)} leídos ahora · {fmtInt(review.no_transaction)} sin movimiento
        {review.failed_messages > 0 && <> · <span className="text-status-crit-text dark:text-red-400">{fmtInt(review.failed_messages)} con error</span></>}
      </p>
      {items && (
        <p>
          <strong>{fmtInt(movements)}</strong> movimientos: {fmtInt(counts.new)} nuevos, {fmtInt(counts.exists)} ya registrados
          {counts.no_account > 0 && <>, {fmtInt(counts.no_account)} sin cuenta</>}.
        </p>
      )}
      {review.jobs_failed > 0 && (
        <p className="text-status-warn-text dark:text-amber-300">
          {fmtInt(review.jobs_failed)} de {fmtInt(review.jobs_total)} lecturas fallaron{review.last_error ? ` (${review.last_error})` : ''}.
        </p>
      )}
    </div>
  );
};

const ItemRow = ({ item, checked, onToggle }) => {
  const disabled = !selectable(item);
  const day = new Intl.DateTimeFormat('es-CO', { day: 'numeric', month: 'short' }).format(new Date(item.date));
  const amount = formatMoney(item.amount, item.currency || undefined);
  return (
    <li className="py-2.5">
      <label className={`flex items-start gap-3 ${disabled ? 'opacity-60' : 'cursor-pointer'}`}>
        <input type="checkbox" className="mt-1 h-4 w-4 rounded border-gray-300 text-topi-500 focus:ring-topi-500"
          checked={checked} disabled={disabled} onChange={() => onToggle(item.id)}
          aria-label={`${item.description} ${amount}`} />
        <span className="flex-1 min-w-0 flex flex-col gap-0.5">
          <span className="flex items-baseline justify-between gap-2">
            <span className="text-sm font-medium truncate">{item.description}</span>
            <span className={`shrink-0 text-sm font-semibold tabular-nums ${item.expense ? '' : 'text-money-in dark:text-money-in-dark'}`}>
              {item.expense ? '-' : '+'}{amount}
            </span>
          </span>
          <span className="text-xs text-ink-2 dark:text-gray-400 flex flex-wrap gap-x-2 gap-y-0.5">
            <span>{day}</span>
            <span>{item.account_name || 'Sin cuenta'}</span>
            {item.state === 'exists' && <span className="font-semibold">Ya registrado</span>}
            {item.state === 'no_account' && <span className="font-semibold text-status-warn-text dark:text-amber-300">No se sabe la cuenta</span>}
            {item.should_verify && <span>Irá a Por revisar</span>}
            {item.card_payment && <span>Pago de tarjeta</span>}
          </span>
        </span>
      </label>
    </li>
  );
};

const defaultApi = { getEmailReviews, createEmailReview, getEmailReview, applyEmailReview, discardEmailReview };

/**
 * "Leer correos" de una persona (migración 000057): leer un rango de días, ver lo encontrado y elegir qué entra a
 * sus transacciones. Solo con su consentimiento (Política §4): nadie lee datos de Gmail sin que la persona lo pida.
 */
const EmailReviewSheet = ({ user, onClose, api = defaultApi }) => {
  const open = Boolean(user);
  const [overview, setOverview] = useState(null);
  const [form, setForm] = useState({ accountIds: [], from: '', to: '', reprocess: false, consent: '' });
  const [detail, setDetail] = useState(null); // { review, items }
  const [chosen, setChosen] = useState(new Set());
  const [result, setResult] = useState(null);
  const [status, setStatus] = useState('loading'); // loading | form | detail | working | done | error
  const [error, setError] = useState(null);
  const fromId = useId();
  const toId = useId();
  const consentId = useId();

  const loadOverview = useCallback(async () => {
    setStatus('loading');
    setError(null);
    try {
      const data = await api.getEmailReviews(user.id);
      setOverview(data);
      const readable = (data.accounts || []).filter((a) => !a.broken).map((a) => a.id);
      setForm((f) => ({
        ...f,
        accountIds: readable,
        from: f.from || shiftDay(data.today, -6),
        to: f.to || data.today,
      }));
      setStatus('form');
    } catch (err) {
      setError(errorText(err));
      setStatus('error');
    }
  }, [api, user]);

  useEffect(() => {
    if (!user) return;
    setDetail(null);
    setResult(null);
    setForm({ accountIds: [], from: '', to: '', reprocess: false, consent: '' });
    loadOverview();
  }, [user]); // eslint-disable-line react-hooks/exhaustive-deps

  const openReview = useCallback(async (reviewId) => {
    setError(null);
    try {
      const data = await api.getEmailReview(user.id, reviewId);
      setDetail(data);
      setChosen(new Set((data.items || []).filter(selectable).map((i) => i.id)));
      setResult(null);
      setStatus('detail');
    } catch (err) {
      setError(errorText(err));
    }
  }, [api, user]);

  // Mientras lee, se consulta cada pocos segundos
  const readingId = detail?.review?.status === 'reading' ? detail.review.id : null;
  useEffect(() => {
    if (!readingId || status !== 'detail') return undefined;
    const timer = setTimeout(() => { openReview(readingId); }, POLL_MS);
    return () => clearTimeout(timer);
  }, [readingId, status, detail, openReview]);

  const toggleAccount = (id) => setForm((f) => ({
    ...f,
    accountIds: f.accountIds.includes(id) ? f.accountIds.filter((x) => x !== id) : [...f.accountIds, id],
  }));
  const toggleItem = (id) => setChosen((prev) => {
    const next = new Set(prev);
    if (next.has(id)) next.delete(id); else next.add(id);
    return next;
  });

  const minDay = overview ? shiftDay(form.to || overview.today, -(overview.max_days - 1)) : undefined;
  const canRead = form.accountIds.length > 0 && form.from && form.to && form.from <= form.to && form.consent.trim().length > 0;

  const read = async () => {
    setStatus('working');
    setError(null);
    try {
      const review = await api.createEmailReview(user.id, {
        account_ids: form.accountIds, from: form.from, to: form.to, reprocess: form.reprocess, consent_note: form.consent.trim(),
      });
      setDetail({ review, items: [] });
      setStatus('detail');
    } catch (err) {
      setError(errorText(err));
      setStatus('form');
    }
  };

  const apply = async () => {
    setStatus('working');
    setError(null);
    try {
      setResult(await api.applyEmailReview(user.id, detail.review.id, [...chosen]));
      setStatus('done');
    } catch (err) {
      setError(errorText(err));
      setStatus('detail');
    }
  };

  const discard = async () => {
    setStatus('working');
    setError(null);
    try {
      await api.discardEmailReview(user.id, detail.review.id);
      await loadOverview();
    } catch (err) {
      setError(errorText(err));
      setStatus('detail');
    }
  };

  const back = () => { setDetail(null); loadOverview(); };

  const review = detail?.review;
  let footer = null;
  if (status === 'form' || (status === 'working' && !detail)) {
    footer = <Button className="w-full" onClick={read} disabled={!canRead} loading={status === 'working'}>Leer estos correos</Button>;
  } else if ((status === 'detail' || status === 'working') && review?.status === 'ready') {
    footer = (
      <div className="flex gap-2">
        <Button variant="secondary" className="flex-1" onClick={discard} disabled={status === 'working'}>Descartar todo</Button>
        <Button className="flex-1" onClick={apply} disabled={chosen.size === 0} loading={status === 'working'}>
          Incorporar {fmtInt(chosen.size)}
        </Button>
      </div>
    );
  } else if (status === 'detail' && review?.status === 'reading') {
    footer = <Button variant="secondary" className="w-full" onClick={discard}>Cancelar lectura</Button>;
  } else if (status === 'done' || status === 'detail') {
    footer = <Button variant="secondary" className="w-full" onClick={back}>Volver</Button>;
  }

  return (
    <Sheet open={open} onClose={onClose} size="lg" title="Leer correos"
      description={user ? `${user.name || 'Sin nombre'} · un rango de días, revisado antes de entrar` : ''} footer={footer}>
      {status === 'loading' && <p className="text-sm text-ink-2 dark:text-gray-400">Cargando…</p>}

      {(status === 'form' || (status === 'working' && !detail)) && overview && (
        <div className="flex flex-col gap-5">
          <div role="note" className="flex gap-2 rounded-xl bg-amber-50 dark:bg-amber-950/40 p-3 text-sm text-gray-800 dark:text-gray-100">
            <ExclamationTriangleIcon className="w-5 h-5 shrink-0 text-amber-600 dark:text-amber-400" aria-hidden="true" />
            <span>
              Vas a ver la descripción, el monto y la fecha de sus movimientos. Hazlo solo si la persona lo pidió
              (Política de privacidad §4: nadie lee sus datos de Gmail sin su consentimiento).
            </span>
          </div>

          <fieldset className="flex flex-col gap-2">
            <legend className="text-sm font-medium mb-1">Cuentas</legend>
            {overview.accounts.length === 0 && <p className="text-sm text-ink-2 dark:text-gray-400">No tiene cuentas que se lean del correo.</p>}
            {overview.accounts.map((a) => (
              <label key={a.id} className={`flex items-center gap-3 text-sm ${a.broken ? 'opacity-60' : 'cursor-pointer'}`}>
                <input type="checkbox" className="h-4 w-4 rounded border-gray-300 text-topi-500 focus:ring-topi-500"
                  checked={form.accountIds.includes(a.id)} disabled={a.broken} onChange={() => toggleAccount(a.id)} />
                <span className="flex-1 min-w-0">
                  <span className="font-medium">{a.name}</span>
                  <span className="text-ink-2 dark:text-gray-400"> · {a.bank} · {a.currency} · {a.connection}</span>
                  {a.broken && <span className="text-status-crit-text dark:text-red-400"> · conexión caída</span>}
                </span>
              </label>
            ))}
          </fieldset>

          <div className="grid grid-cols-2 gap-3">
            <div className="flex flex-col gap-1.5">
              <label htmlFor={fromId} className="text-sm font-medium">Desde</label>
              <input id={fromId} type="date" value={form.from} max={form.to || overview.today} min={minDay}
                onChange={(e) => setForm({ ...form, from: e.target.value })}
                className="h-10 px-3 rounded-xl border border-gray-300 dark:border-gray-600 bg-white dark:bg-gray-900 text-sm" />
            </div>
            <div className="flex flex-col gap-1.5">
              <label htmlFor={toId} className="text-sm font-medium">Hasta</label>
              <input id={toId} type="date" value={form.to} min={form.from} max={overview.today}
                onChange={(e) => setForm({ ...form, to: e.target.value })}
                className="h-10 px-3 rounded-xl border border-gray-300 dark:border-gray-600 bg-white dark:bg-gray-900 text-sm" />
            </div>
          </div>
          <p className="-mt-3 text-xs text-ink-2 dark:text-gray-400">
            Días completos en su zona horaria ({overview.zone}); hoy allá es {fmtDayOnly(overview.today)}. Máximo {overview.max_days} días.
          </p>

          <label className="flex items-start gap-3 text-sm cursor-pointer">
            <input type="checkbox" className="mt-0.5 h-4 w-4 rounded border-gray-300 text-topi-500 focus:ring-topi-500"
              checked={form.reprocess} onChange={(e) => setForm({ ...form, reprocess: e.target.checked })} />
            <span>
              Volver a leer los correos que Topi ya leyó
              <span className="block text-xs text-ink-2 dark:text-gray-400">Cuesta una llamada al modelo por correo. Apagado, solo se leen los que faltan.</span>
            </span>
          </label>

          <div className="flex flex-col gap-1.5">
            <label htmlFor={consentId} className="text-sm font-medium">¿Cómo lo pidió la persona?</label>
            <textarea id={consentId} rows={2} maxLength={300} value={form.consent}
              onChange={(e) => setForm({ ...form, consent: e.target.value })}
              placeholder="Ej.: escribió a soporte el 1-dic porque le faltan movimientos de noviembre"
              className="w-full rounded-xl border border-gray-300 dark:border-gray-600 bg-white dark:bg-gray-900 p-2.5 text-sm" />
            <p className="text-xs text-ink-2 dark:text-gray-400">Queda guardado con la lectura. Sin esto no se lee.</p>
          </div>

          {overview.reviews.length > 0 && (
            <div className="flex flex-col gap-2">
              <h3 className="text-sm font-medium">Lecturas recientes</h3>
              <ul className="flex flex-col divide-y divide-gray-100 dark:divide-gray-700/60">
                {overview.reviews.map((r) => (
                  <li key={r.id}>
                    <button type="button" onClick={() => openReview(r.id)}
                      className="w-full py-2 flex items-center justify-between gap-3 text-left text-sm hover:bg-gray-50 dark:hover:bg-gray-800 rounded-lg px-1 focus:outline-none focus-visible:ring-2 focus-visible:ring-topi-500">
                      <span className="min-w-0">
                        <span className="block">{fmtRange(r.from, r.to)}</span>
                        <span className="block text-xs text-ink-2 dark:text-gray-400">{fmtDateTime(r.created_at)}</span>
                      </span>
                      <StatusPill status={r.status} />
                    </button>
                  </li>
                ))}
              </ul>
            </div>
          )}
        </div>
      )}

      {(status === 'detail' || (status === 'working' && detail)) && review && (
        <div className="flex flex-col gap-4">
          <div className="flex items-center justify-between gap-2">
            <button type="button" onClick={back}
              className="inline-flex items-center gap-1 text-sm text-ink-2 dark:text-gray-400 hover:text-gray-900 dark:hover:text-gray-100">
              <ArrowLeftIcon className="w-4 h-4" aria-hidden="true" /> Lecturas
            </button>
            <StatusPill status={review.status} />
          </div>

          {review.status === 'reading' && (
            <p role="status" className="text-sm">
              Leyendo {fmtRange(review.from, review.to)}… {fmtInt(review.jobs_done + review.jobs_failed)} de {fmtInt(review.jobs_total)} remitentes listos
              {review.listed > 0 && <> · {fmtInt(review.listed)} correos listados</>}.
            </p>
          )}

          {review.status !== 'reading' && <ReadSummary review={review} items={review.status === 'ready' ? detail.items : null} />}

          {review.status === 'applied' && (
            <p className="text-sm">Se eligieron {fmtInt(review.approved)}: {fmtInt(review.created)} creados y {fmtInt(review.skipped)} que ya estaban.</p>
          )}
          {review.status === 'expired' && <p className="text-sm text-ink-2 dark:text-gray-400">Nadie decidió en 7 días: se borró lo encontrado.</p>}

          {review.status === 'ready' && detail.items.length === 0 && (
            <p className="text-sm text-ink-2 dark:text-gray-400">No se encontró ningún movimiento en ese rango. Puedes descartarla.</p>
          )}
          {review.status === 'ready' && detail.items.length > 0 && (
            <ul aria-label="Movimientos encontrados" className="flex flex-col divide-y divide-gray-100 dark:divide-gray-700/60">
              {detail.items.map((item) => (
                <ItemRow key={item.id} item={item} checked={chosen.has(item.id)} onToggle={toggleItem} />
              ))}
            </ul>
          )}
          {review.consent_note && <p className="text-xs text-ink-2 dark:text-gray-400">Pedido: {review.consent_note}</p>}
        </div>
      )}

      {status === 'done' && result && (
        <div role="status" className="flex flex-col items-center text-center gap-3 py-6">
          <CheckCircleIcon className="w-12 h-12 text-green-600 dark:text-green-400" aria-hidden="true" />
          <p className="font-semibold">Listo: {fmtInt(result.created)} movimientos nuevos en sus transacciones.</p>
          {result.skipped > 0 && <p className="text-sm text-ink-2 dark:text-gray-300">{fmtInt(result.skipped)} ya estaban y no se duplicaron.</p>}
          <p className="text-sm text-ink-2 dark:text-gray-300">Lo demás se descartó.</p>
        </div>
      )}

      {error && <p role="alert" className="text-sm text-status-crit dark:text-red-300 mt-3">{error}</p>}
    </Sheet>
  );
};

export default EmailReviewSheet;
