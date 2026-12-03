"""Acceso directo a Postgres (psycopg 3) solo para lo que es del worker:
email_jobs, email_sync_state, processed_emails, worker_heartbeat, fx_rates, refresh de vistas y limpieza.
Las migraciones viven en la API (golang-migrate): el worker no migra."""

from __future__ import annotations

from dataclasses import dataclass
from datetime import date, datetime
from decimal import Decimal
from typing import Any, Iterable

from psycopg.rows import dict_row
from psycopg.types.json import Jsonb
from psycopg_pool import ConnectionPool

# estados de processed_emails que ya no hay que volver a extraer
DONE_STATUSES = ("transaction", "no_transaction")


@dataclass(frozen=True)
class Job:
    id: int
    payload: dict[str, Any]
    priority: int
    attempts: int
    dedupe_key: str | None


class Database:
    def __init__(self, dsn: str, max_size: int = 4, pool: ConnectionPool | None = None, connect_timeout: float = 15.0):
        if pool is None:
            pool = ConnectionPool(
                dsn,
                min_size=1,
                max_size=max_size,
                kwargs={"row_factory": dict_row, "autocommit": True},
                timeout=30.0,
                open=True,
            )
            # falla rápido si la DB no responde al arrancar (el contenedor se reinicia)
            pool.wait(timeout=connect_timeout)
        self.pool = pool

    def close(self) -> None:
        self.pool.close()

    # ------------------------------------------------------------------ email_jobs

    def claim_job(self, worker_id: str, only_email_ids: Iterable[int] = ()) -> Job | None:
        """Toma el siguiente job pendiente (FOR UPDATE SKIP LOCKED: varios workers no chocan).
        Con `only_email_ids` (WORKER_ONLY_EMAIL_IDS) solo toma jobs de esas conexiones y no toca
        los demás."""
        email_ids = [int(i) for i in only_email_ids]
        with self.pool.connection() as conn:
            row = conn.execute(
                """
                UPDATE email_jobs
                SET status = 'running', locked_at = now(), locked_by = %(worker)s,
                    attempts = attempts + 1, updated_at = now()
                WHERE id = (
                    SELECT id FROM email_jobs
                    WHERE status = 'pending' AND run_after <= now()
                      AND (cardinality(%(email_ids)s::bigint[]) = 0
                           OR (payload->>'email_id')::bigint = ANY(%(email_ids)s::bigint[]))
                    ORDER BY priority DESC, run_after, id
                    FOR UPDATE SKIP LOCKED
                    LIMIT 1
                )
                RETURNING id, payload, priority, attempts, dedupe_key
                """,
                {"worker": worker_id, "email_ids": email_ids},
            ).fetchone()
        if not row:
            return None
        return Job(row["id"], row["payload"], row["priority"], row["attempts"], row["dedupe_key"])

    def requeue_orphans(self, minutes: int) -> int:
        """Jobs `running` con locked_at viejo (el worker murió): vuelven a `pending`."""
        with self.pool.connection() as conn:
            cur = conn.execute(
                """
                UPDATE email_jobs
                SET status = 'pending', locked_at = NULL, locked_by = NULL, updated_at = now()
                WHERE status = 'running' AND locked_at < now() - make_interval(mins => %(minutes)s)
                """,
                {"minutes": minutes},
            )
            return cur.rowcount

    def set_job_progress(self, job_id: int, progress: dict) -> None:
        """Conteos del avance del job (plan/31): la app muestra "Leyendo 12 de 22 correos"."""
        with self.pool.connection() as conn:
            conn.execute("UPDATE email_jobs SET progress = %s WHERE id = %s", (Jsonb(progress), job_id))

    def complete_job(self, job_id: int) -> None:
        self._finish(job_id, "done", None)

    def fail_job(self, job_id: int, error: str) -> None:
        self._finish(job_id, "failed", error)

    def _finish(self, job_id: int, status: str, error: str | None) -> None:
        with self.pool.connection() as conn:
            conn.execute(
                """
                UPDATE email_jobs
                SET status = %(status)s, last_error = %(error)s, locked_at = NULL, updated_at = now()
                WHERE id = %(id)s
                """,
                {"id": job_id, "status": status, "error": error},
            )

    def retry_job(self, job_id: int, error: str, delay_seconds: int) -> None:
        with self.pool.connection() as conn:
            conn.execute(
                """
                UPDATE email_jobs
                SET status = 'pending', last_error = %(error)s, locked_at = NULL, locked_by = NULL,
                    run_after = now() + make_interval(secs => %(delay)s), updated_at = now()
                WHERE id = %(id)s
                """,
                {"id": job_id, "error": error, "delay": delay_seconds},
            )

    def enqueue_jobs(self, jobs: Iterable[tuple[dict[str, Any], str]], priority: int = 0) -> int:
        """Encola (payload, dedupe_key). Si ya hay un job pendiente o corriendo para la misma
        clave no se duplica (índice único parcial email_jobs_active_dedupe)."""
        inserted = 0
        with self.pool.connection() as conn:
            for payload, dedupe_key in jobs:
                cur = conn.execute(
                    """
                    INSERT INTO email_jobs (payload, priority, dedupe_key)
                    VALUES (%(payload)s, %(priority)s, %(key)s)
                    ON CONFLICT (dedupe_key) WHERE status IN ('pending','running') AND dedupe_key IS NOT NULL
                    DO NOTHING
                    """,
                    {"payload": Jsonb(payload), "priority": priority, "key": dedupe_key},
                )
                inserted += cur.rowcount
        return inserted

    # ------------------------------------------------------------------ email_reviews (000057)

    def clear_review_items(self, review_id: int, job_key: str) -> None:
        """Un reintento del job vuelve a escribir sus candidatos desde cero."""
        with self.pool.connection() as conn:
            conn.execute("DELETE FROM email_review_items WHERE review_id = %s AND job_key = %s", (review_id, job_key))

    def add_review_items(self, review_id: int, job_key: str, items: list[dict[str, Any]]) -> None:
        """Candidatos de una lectura manual: lo que se crearía, sin crearlo."""
        with self.pool.connection() as conn:
            with conn.cursor() as cur:
                cur.executemany(
                    """
                    INSERT INTO email_review_items (review_id, job_key, account_id, description, expense, amount, date,
                      should_verify, card_payment, source_message_id, source_account_hint)
                    VALUES (%(review_id)s, %(job_key)s, %(account_id)s, %(description)s, %(expense)s, %(amount)s,
                      %(date)s, %(should_verify)s, %(card_payment)s, %(source_message_id)s, %(source_account_hint)s)
                    """,
                    [{**item, "review_id": review_id, "job_key": job_key} for item in items],
                )

    def finish_review_job(self, review_id: int, counts: dict[str, int] | None, error: str | None) -> None:
        """Suma un job terminado (counts) o fallido (counts=None) a su revisión. Cuando terminan todos, la revisión
        queda lista (o fallida si ninguno salió). jobs_total lo pone la API después de encolar: mientras sea 0,
        la revisión sigue leyendo (la API cierra la cuenta si los jobs terminan antes)."""
        ok = counts is not None
        counts = counts or {}
        with self.pool.connection() as conn:
            conn.execute(
                """
                UPDATE email_reviews SET
                  jobs_done = jobs_done + %(done)s,
                  jobs_failed = jobs_failed + %(failed)s,
                  listed = listed + %(listed)s,
                  skipped_seen = skipped_seen + %(skipped_seen)s,
                  extracted = extracted + %(extracted)s,
                  no_transaction = no_transaction + %(no_transaction)s,
                  failed_messages = failed_messages + %(failed_messages)s,
                  last_error = coalesce(%(error)s, last_error),
                  status = CASE
                    WHEN status = 'reading' AND jobs_total > 0
                         AND jobs_done + jobs_failed + 1 >= jobs_total
                      THEN CASE WHEN jobs_done + %(done)s > 0 THEN 'ready' ELSE 'failed' END
                    ELSE status END,
                  updated_at = now()
                WHERE id = %(id)s
                """,
                {"id": review_id, "done": int(ok), "failed": int(not ok), "error": error,
                 "listed": counts.get("listed", 0), "skipped_seen": counts.get("skipped_seen", 0),
                 "extracted": counts.get("extracted", 0), "no_transaction": counts.get("no_transaction", 0),
                 "failed_messages": counts.get("failed_messages", 0)},
            )

    # ------------------------------------------------------------------ email_sync_state

    def get_last_run(self, email_id: int, sender_email: str) -> datetime | None:
        with self.pool.connection() as conn:
            row = conn.execute(
                "SELECT last_run FROM email_sync_state WHERE email_id = %s AND sender_email = %s",
                (email_id, sender_email),
            ).fetchone()
        return row["last_run"] if row else None

    def set_last_run(self, email_id: int, sender_email: str, last_run: datetime,
                     first_found: int | None = None) -> None:
        """Mueve last_run. En la primera lectura (first_found) guarda además cuántos correos encontró: con eso la
        app sabe enseguida si el remitente no tiene correos o si hay correos que aún no sabe leer (plan/30)."""
        with self.pool.connection() as conn:
            conn.execute(
                """
                INSERT INTO email_sync_state (email_id, sender_email, last_run, first_found, first_read_at)
                VALUES (%s, %s, %s, %s, CASE WHEN %s::int IS NULL THEN NULL ELSE now() END)
                ON CONFLICT (email_id, sender_email)
                DO UPDATE SET last_run = EXCLUDED.last_run, updated_at = now(),
                  first_found = coalesce(email_sync_state.first_found, EXCLUDED.first_found),
                  first_read_at = coalesce(email_sync_state.first_read_at, EXCLUDED.first_read_at)
                """,
                (email_id, sender_email, last_run, first_found, first_found),
            )

    # ------------------------------------------------------------------ processed_emails

    def done_message_ids(self, email_id: int, message_ids: list[str]) -> set[str]:
        """Mensajes ya extraídos con éxito: se omiten sin llamar a Gemini.
        Los que quedaron en pending/error (p. ej. Gemini cayó) se vuelven a intentar."""
        if not message_ids:
            return set()
        with self.pool.connection() as conn:
            rows = conn.execute(
                """
                SELECT provider_message_id FROM processed_emails
                WHERE email_id = %s AND provider_message_id = ANY(%s) AND status = ANY(%s)
                """,
                (email_id, message_ids, list(DONE_STATUSES)),
            ).fetchall()
        return {row["provider_message_id"] for row in rows}

    def register_message(
        self,
        *,
        user_id: str,
        email_id: int,
        provider: str,
        message_id: str,
        sender: str | None,
        received_at: datetime | None,
        extractor: str,
    ) -> None:
        """Registra el mensaje (solo metadatos, nunca el cuerpo) antes de extraerlo."""
        with self.pool.connection() as conn:
            conn.execute(
                """
                INSERT INTO processed_emails
                    (user_id, email_id, provider, provider_message_id, sender, received_at, extractor, status)
                VALUES (%s, %s, %s, %s, %s, %s, %s, 'pending')
                ON CONFLICT (email_id, provider_message_id)
                DO UPDATE SET status = 'pending', error = NULL, extractor = EXCLUDED.extractor
                """,
                (user_id, email_id, provider, message_id, sender, received_at, extractor),
            )

    def update_message(
        self,
        email_id: int,
        message_id: str,
        status: str,
        transaction_ids: list[int] | None = None,
        error: str | None = None,
    ) -> None:
        with self.pool.connection() as conn:
            conn.execute(
                """
                UPDATE processed_emails
                SET status = %s, transaction_ids = %s, error = %s
                WHERE email_id = %s AND provider_message_id = %s
                """,
                (status, transaction_ids, error, email_id, message_id),
            )

    # ------------------------------------------------------------------ llm_usage

    def record_llm_usage(self, *, user_id: str, feature: str, model: str, tokens_in: int, tokens_out: int) -> None:
        """Tokens de una llamada al modelo (plan/25). Sin contenido: solo conteos."""
        with self.pool.connection() as conn:
            conn.execute(
                """
                INSERT INTO llm_usage (user_id, feature, model, tokens_in, tokens_out)
                SELECT %s, %s, %s, %s, %s
                WHERE EXISTS (SELECT 1 FROM users WHERE id = %s)
                """,
                (user_id, feature, model, tokens_in, tokens_out, user_id),
            )

    # ------------------------------------------------------------------ heartbeat

    def heartbeat(self, worker_id: str, version: str | None) -> None:
        """Marca este proceso como vivo (GET /health de la API lo lee). Cada reinicio es un worker_id
        nuevo (host:pid): las filas de procesos que ya no laten se borran a los 7 días."""
        with self.pool.connection() as conn:
            conn.execute(
                """
                INSERT INTO worker_heartbeat (worker_id, last_seen, version) VALUES (%s, now(), %s)
                ON CONFLICT (worker_id) DO UPDATE SET last_seen = now(), version = EXCLUDED.version
                """,
                (worker_id, version),
            )
            conn.execute("DELETE FROM worker_heartbeat WHERE last_seen < now() - interval '7 days'")

    # ------------------------------------------------------------------ fx_rates

    def active_currencies(self) -> set[str]:
        with self.pool.connection() as conn:
            rows = conn.execute("SELECT code FROM currencies WHERE is_active").fetchall()
        return {row["code"] for row in rows}

    def oldest_transaction_date(self) -> date | None:
        with self.pool.connection() as conn:
            row = conn.execute("SELECT min(date)::date AS d FROM transactions").fetchone()
        return row["d"]

    def earliest_rate_date(self, source: str) -> date | None:
        with self.pool.connection() as conn:
            row = conn.execute("SELECT min(rate_date) AS d FROM fx_rates WHERE source = %s", (source,)).fetchone()
        return row["d"]

    def upsert_fx_rates(self, rates: Iterable[tuple[str, date, Decimal, str]]) -> int:
        """Inserta tasas (quote, rate_date, rate, source) con base USD. Idempotente: si ya existe
        la misma tasa no hace nada; si la fuente la corrigió, la actualiza. Devuelve las filas
        insertadas o cambiadas."""
        unique = {(q, d, s): r for q, d, r, s in rates}  # un ON CONFLICT no puede tocar la misma fila dos veces
        if not unique:
            return 0
        quotes, dates, values, sources = [], [], [], []
        for (q, d, s), r in unique.items():
            quotes.append(q)
            dates.append(d)
            values.append(r)
            sources.append(s)
        with self.pool.connection() as conn:
            return conn.execute(
                """
                INSERT INTO fx_rates (base, quote, rate_date, rate, source)
                SELECT 'USD', q, d, r, s
                FROM unnest(%s::text[], %s::date[], %s::numeric[], %s::text[]) AS t(q, d, r, s)
                ON CONFLICT (base, quote, rate_date, source) DO UPDATE
                  SET rate = EXCLUDED.rate, fetched_at = now()
                  WHERE fx_rates.rate IS DISTINCT FROM EXCLUDED.rate
                """,
                (quotes, dates, values, sources),
            ).rowcount

    def refresh_admin_metrics(self, days: int) -> int | None:
        """Precálculo del panel admin (función de la migración 000043): metrics_daily de los últimos `days` días y
        las vistas admin_*. Con un advisory lock: si otra corrida lo tiene, se omite (None)."""
        with self.pool.connection() as conn:
            got = conn.execute("SELECT pg_try_advisory_lock(hashtext('topi:admin_metrics')) AS ok").fetchone()
            if not (got["ok"] if isinstance(got, dict) else got[0]):
                return None
            try:
                row = conn.execute(
                    "SELECT refresh_admin_metrics(((now() AT TIME ZONE 'America/Bogota')::date - %s)::date) AS n",
                    (days,),
                ).fetchone()
                return int(row["n"] if isinstance(row, dict) else row[0])
            finally:
                conn.execute("SELECT pg_advisory_unlock(hashtext('topi:admin_metrics'))")

    def fill_pending_fx(self) -> int:
        """Completa fx_rate/amount_base de las transacciones que no tenían tasa (función de la
        migración 000024). Devuelve cuántas quedaron completas."""
        with self.pool.connection() as conn:
            return conn.execute("SELECT fill_pending_fx() AS n").fetchone()["n"]

    # ------------------------------------------------------------------ daily_account_totals

    def reconcile_daily_totals(self) -> list[str]:
        """Recalcula los usuarios cuyos totales no cuadran con transactions y los devuelve."""
        with self.pool.connection() as conn:
            rows = conn.execute("SELECT user_id FROM reconcile_daily_account_totals()").fetchall()
        return [row["user_id"] for row in rows]

    # ------------------------------------------------------------------ limpieza

    def cleanup(self, job_days: int, processed_days: int, events_months: int = 13) -> dict[str, int]:
        with self.pool.connection() as conn:
            jobs = conn.execute(
                """
                DELETE FROM email_jobs
                WHERE status IN ('done','failed') AND updated_at < now() - make_interval(days => %s)
                """,
                (job_days,),
            ).rowcount
            processed = conn.execute(
                "DELETE FROM processed_emails WHERE created_at < now() - make_interval(days => %s)",
                (processed_days,),
            ).rowcount
            # métricas del panel admin: retención 13 meses (plan/25)
            events = conn.execute(
                "DELETE FROM product_events WHERE created_at < now() - make_interval(months => %s)",
                (events_months,),
            ).rowcount
            usage = conn.execute(
                "DELETE FROM llm_usage WHERE created_at < now() - make_interval(months => %s)",
                (events_months,),
            ).rowcount
            # revisiones de lectura manual (000057): nadie las atendió en 7 días → vencidas y sin sus candidatos
            conn.execute(
                """
                UPDATE email_reviews SET status = 'expired', updated_at = now()
                WHERE status IN ('reading', 'ready', 'failed') AND created_at < now() - interval '7 days'
                """
            )
            review_items = conn.execute(
                """
                DELETE FROM email_review_items i USING email_reviews r
                WHERE i.review_id = r.id AND r.status NOT IN ('reading', 'ready', 'applying')
                """
            ).rowcount
        return {"email_jobs": jobs, "processed_emails": processed, "product_events": events, "llm_usage": usage,
                "email_review_items": review_items}
