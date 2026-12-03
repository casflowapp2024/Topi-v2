"""Flujo de un job de lectura (reemplaza la Lambda extract_emails_new y la cola de AWS). Ver plan/03, "Flujo de un job".

Idempotencia (lo más importante de la fase):
1. processed_emails: un mensaje ya extraído con éxito se omite **sin llamar a Gemini**;
2. transactions.source_message_id: la API inserta con ON CONFLICT DO NOTHING;
3. dedupe del empalme legado en la API (lo que AWS ya había guardado).
Por eso el solape de SYNC_OVERLAP_MINUTES al buscar es gratis.
"""

from __future__ import annotations

from dataclasses import dataclass, field
from datetime import datetime, timedelta, timezone
from typing import Any, Callable
from zoneinfo import ZoneInfo

from worker import log
from worker.api_client import TopiApi
from worker.config import Settings
from worker.db import Database, Job
from worker.errors import (
    CredentialError, PermanentJobError, TransientError, WorkerError, backoff_seconds, classify,
)
from worker.extractors.base import AccountRef, TransactionExtractor
from worker.mapping import (
    API_DATE_FORMAT, candidate_ids, detect_card_payment, detect_currencies, flag_card_payments, flag_currency_mismatch,
    is_account_digits, map_account_ids, to_api_date,
)
from worker.providers.base import MailProvider
from worker.providers.senders import split_senders

logger = log.get(__name__)

REQUIRED_FIELDS = ("user_id", "user_mail", "email_id", "user_provider", "sender_email", "accounts")

ProviderFactory = Callable[[str, dict, Settings], MailProvider]


@dataclass(frozen=True)
class Review:
    """Lectura manual de un rango desde el panel admin (migración 000057): lee [since, until) sin crear
    transacciones ni tocar processed_emails ni email_sync_state; deja los candidatos en email_review_items."""
    id: int
    job_key: str
    since: datetime
    until: datetime
    reprocess: bool


def parse_review(payload: dict[str, Any]) -> Review | None:
    review_id = int(payload.get("review_id") or 0)
    if not review_id:
        return None
    try:
        since = datetime.fromisoformat(str(payload["since"]).replace("Z", "+00:00"))
        until = datetime.fromisoformat(str(payload["until"]).replace("Z", "+00:00"))
    except (KeyError, ValueError) as exc:
        raise PermanentJobError(f"revisión {review_id} sin rango válido") from exc
    if since.tzinfo is None or until.tzinfo is None or since >= until:
        raise PermanentJobError(f"revisión {review_id} con rango inválido")
    return Review(review_id, f"{payload['email_id']}:{payload['sender_email']}", since, until,
                  bool(payload.get("reprocess")))


def default_provider_factory(provider: str, tokens: dict, settings: Settings) -> MailProvider:
    if provider == "gmail" and not (settings.gmail_client_id and settings.gmail_client_secret):
        raise PermanentJobError("GMAIL_CLIENT_ID/GMAIL_CLIENT_SECRET no están configurados")
    if provider == "outlook" and not (settings.outlook_client_id and settings.outlook_client_secret):
        raise PermanentJobError("OUTLOOK_CLIENT_ID/OUTLOOK_CLIENT_SECRET no están configurados")
    if provider == "gmail":
        from worker.providers.gmail import GmailProvider

        return GmailProvider.from_tokens(tokens, settings.gmail_client_id, settings.gmail_client_secret,
                                         settings.gmail_token_uri)
    if provider == "outlook":
        from worker.providers.outlook import OutlookProvider

        return OutlookProvider.from_tokens(tokens, settings.outlook_client_id, settings.outlook_client_secret,
                                           settings.outlook_token_uri)
    raise PermanentJobError(f"proveedor de correo no soportado: {provider!r}")


@dataclass
class JobResult:
    listed: int = 0
    skipped_seen: int = 0
    extracted: int = 0
    no_transaction: int = 0
    failed_messages: int = 0
    created: list[int] = field(default_factory=list)
    skipped_api: list[dict] = field(default_factory=list)
    would_create: list[dict] = field(default_factory=list)  # dry run
    last_run_updated: bool = False


def first_day_of_month(now: datetime, tz: str) -> datetime:
    """Día 1 del mes en curso a las 00:00, en la zona del usuario (hora Bogotá)."""
    local = now.astimezone(ZoneInfo(tz))
    return local.replace(day=1, hour=0, minute=0, second=0, microsecond=0)


# Antes de este día del mes, la primera lectura trae también el mes anterior completo (plan/30, D4): quien se
# registra a comienzos de mes ve movimientos de entrada y no un mes casi vacío.
PREVIOUS_MONTH_UNTIL_DAY = 12

# Cada cuántos correos con movimientos se crean en la API: el Inicio se llena mientras se lee (plan/30, bloque 3)
FLUSH_EVERY = 3


def first_read_since(now: datetime, tz: str) -> datetime:
    """Desde dónde lee la primera vez un remitente: el mes en curso, o también el anterior antes del día 12."""
    start = first_day_of_month(now, tz)
    if now.astimezone(ZoneInfo(tz)).day < PREVIOUS_MONTH_UNTIL_DAY:
        start = (start - timedelta(days=1)).replace(day=1)
    return start


class JobProcessor:
    def __init__(
        self,
        settings: Settings,
        db: Database,
        api: TopiApi,
        extractor: TransactionExtractor,
        provider_factory: ProviderFactory = default_provider_factory,
        now: Callable[[], datetime] = lambda: datetime.now(timezone.utc),
    ):
        self.settings = settings
        self.db = db
        self.api = api
        self.extractor = extractor
        self.provider_factory = provider_factory
        self.now = now

    # ------------------------------------------------------------------ manejo del job

    def handle(self, job: Job) -> str:
        """Procesa el job y deja su estado en la cola. Devuelve el estado final."""
        payload = job.payload or {}
        context = {"job_id": job.id, "email_id": payload.get("email_id"), "attempt": job.attempts}
        try:
            result = self.process(payload, job_id=job.id)
        except Exception as exc:  # noqa: BLE001 - todo se clasifica
            status = self._on_error(job, payload, classify(exc), context)
            if status == "failed":
                self._finish_review(payload, None, str(exc))
            return status

        self.db.complete_job(job.id)
        self._finish_review(payload, result, None)
        logger.info("job done", extra={**context, "listed": result.listed, "skipped_seen": result.skipped_seen,
                                       "extracted": result.extracted, "created_count": len(result.created),
                                       "skipped_api": len(result.skipped_api),
                                       "would_create": len(result.would_create), "dry_run": self.settings.dry_run})
        return "done"

    def _on_error(self, job: Job, payload: dict, error: WorkerError, context: dict) -> str:
        if isinstance(error, CredentialError):
            # único caso que marca la conexión: el usuario debe reconectar el correo
            if self.settings.dry_run:
                logger.warning("dry run: no se marca la conexión", extra={**context, "code": error.code})
            else:
                try:
                    self.api.report_email_error(int(payload["email_id"]), error.code)
                except Exception as exc:  # noqa: BLE001
                    logger.error("no se pudo reportar el error de la conexión", extra={**context, "error": str(exc)})
            self.db.fail_job(job.id, f"{error.code}: {error}")
            logger.warning("job failed: credentials", extra={**context, "code": error.code})
            return "failed"

        if isinstance(error, TransientError) and job.attempts < self.settings.max_attempts:
            delay = backoff_seconds(job.attempts)
            self.db.retry_job(job.id, str(error), delay)
            logger.warning("job retry", extra={**context, "delay_seconds": delay, "error": str(error)})
            return "retry"

        # permanente, o transitorio que agotó los intentos: falla sin marcar la conexión
        self.db.fail_job(job.id, str(error))
        logger.error("job failed", extra={**context, "error": str(error), "kind": type(error).__name__})
        return "failed"

    def _finish_review(self, payload: dict, result: JobResult | None, error: str | None) -> None:
        """Suma el job a su revisión (la revisión queda lista cuando terminan todos sus jobs)."""
        review_id = int(payload.get("review_id") or 0)
        if not review_id:
            return
        counts = None
        if result is not None:
            counts = {"listed": result.listed, "skipped_seen": result.skipped_seen, "extracted": result.extracted,
                      "no_transaction": result.no_transaction, "failed_messages": result.failed_messages}
        try:
            self.db.finish_review_job(review_id, counts, error[:1000] if error else None)
        except Exception as exc:  # noqa: BLE001 - el job ya quedó cerrado
            logger.error("no se pudo cerrar el job en su revisión", extra={"review_id": review_id, "error": str(exc)})

    # ------------------------------------------------------------------ flujo

    def _record_usage(self, user_id: str) -> None:
        """Guarda los tokens de la última llamada al modelo (sin contenido). Nunca hace fallar el job."""
        take = getattr(self.extractor, "take_usage", None)
        usage = take() if callable(take) else None
        if usage is None:
            return
        if self.settings.dry_run:
            logger.info("dry run: tokens del modelo", extra={"model": usage.model, "tokens_in": usage.tokens_in,
                                                             "tokens_out": usage.tokens_out})
            return
        try:
            self.db.record_llm_usage(user_id=user_id, feature="email_parse", model=usage.model,
                                     tokens_in=usage.tokens_in, tokens_out=usage.tokens_out)
        except Exception as exc:  # noqa: BLE001 - la métrica no puede tumbar la lectura
            logger.warning("no se pudo registrar el uso del modelo", extra={"error": str(exc)})

    def _progress(self, job_id: int | None, result: JobResult) -> None:
        """Avance del job para la app (plan/31): solo conteos. Nunca hace fallar el job."""
        if job_id is None or self.settings.dry_run:
            return
        try:
            self.db.set_job_progress(job_id, {
                "listed": result.listed,
                "processed": result.skipped_seen + result.extracted + result.failed_messages,
                "created": len(result.created),
            })
        except Exception as exc:  # noqa: BLE001
            logger.warning("no se pudo guardar el avance del job", extra={"job_id": job_id, "error": str(exc)})

    def process(self, payload: dict[str, Any], job_id: int | None = None) -> JobResult:
        missing = [f for f in REQUIRED_FIELDS if f not in payload]
        if missing:
            raise PermanentJobError(f"payload incompleto, faltan: {', '.join(missing)}")

        user_id = payload["user_id"]
        email_id = int(payload["email_id"])
        provider_name = payload["user_provider"]
        sender_email = payload["sender_email"]
        accounts: dict[str, str] = payload["accounts"] or {}
        currencies: dict[str, str] = payload.get("currencies") or {}  # account_id: moneda (opcional)
        classes: dict[str, str] = payload.get("classes") or {}  # account_id: clase de cuenta (opcional)
        # plan/32: puede no haber dígitos; las cuentas del grupo están en account_ids y classes
        candidates = candidate_ids(payload)
        all_ids = list(dict.fromkeys([*accounts.values(), *classes.keys(), *candidates]))
        if not all_ids:
            raise PermanentJobError("el job no tiene cuentas")

        senders = split_senders(sender_email)
        if not senders:
            raise PermanentJobError(f"remitente vacío o inválido: {sender_email!r}")

        # 2. desde dónde leer: el rango de la revisión, o desde la última corrida
        review = parse_review(payload)
        until: datetime | None = None
        first_read = False
        if review:
            since, until = review.since, review.until
            # un reintento empieza de cero: sin ítems repetidos
            self.db.clear_review_items(review.id, review.job_key)
        else:
            previous_run = self.db.get_last_run(email_id, sender_email)
            first_read = previous_run is None
            last_run = previous_run or first_read_since(self.now(), self.settings.timezone)
            since = last_run - timedelta(minutes=self.settings.sync_overlap_minutes)
        listing_started = self.now()
        # solo lo que crea o marca algo para el usuario; la revisión escribe sus ítems también en dry run
        writes = not self.settings.dry_run and review is None

        # 3. tokens y listado paginado
        tokens = self.api.get_email_tokens(user_id, email_id)
        provider = self.provider_factory(provider_name, tokens, self.settings)
        refs = list(provider.list_messages(senders, since, until))

        result = JobResult(listed=len(refs))
        self._progress(job_id, result)

        # onboarding: el correo ya se pudo leer (como en la Lambda, aunque falle algo después)
        if payload.get("onboarding") and writes:
            self.api.confirm_email_read(user_id)

        # 4. omitir lo ya extraído sin llamar a Gemini (la revisión puede pedir releerlo)
        reread = review is not None and review.reprocess
        done = set() if reread else self.db.done_message_ids(email_id, [r.id for r in refs])
        pending_refs = [r for r in refs if r.id not in done]
        result.skipped_seen = len(refs) - len(pending_refs)

        account_refs = [AccountRef(last4, int(account_id)) for last4, account_id in accounts.items()]
        transactions: list[dict[str, Any]] = []
        messages_with_tx: dict[str, list[dict]] = {}
        failures: list[str] = []

        for ref in pending_refs:
            email = provider.get_message(ref)
            if email.received_at < since or (until is not None and email.received_at >= until):
                continue

            if writes:
                self.db.register_message(
                    user_id=user_id, email_id=email_id, provider=provider_name, message_id=email.id,
                    sender=email.sender, received_at=email.received_at, extractor=self.extractor.name,
                )

            try:
                extracted = self.extractor.extract(email, account_refs)
            except Exception as exc:  # noqa: BLE001
                self._record_usage(user_id)
                error = classify(exc)
                if isinstance(error, CredentialError):
                    raise error
                failures.append(email.id)
                result.failed_messages += 1
                if writes:
                    self.db.update_message(email_id, email.id, "error", error=str(error)[:1000])
                logger.warning("extraction failed", extra={"email_id": email_id, "message_id": email.id,
                                                           "error": str(error)})
                continue

            self._record_usage(user_id)
            found = [t for t in extracted if t.is_transaction]
            result.extracted += 1
            if not found:
                result.no_transaction += 1
                if writes:
                    self.db.update_message(email_id, email.id, "no_transaction")
                continue

            text = f"{email.subject or ''} {email.body or ''}"
            mentioned = detect_currencies(text)
            card_payment = detect_card_payment(text)
            for item in found:
                transaction = {
                    "account_number": item.account_number,
                    "description": item.description or email.subject,
                    "expense": bool(item.expense),
                    "amount": item.amount,
                    "date": to_api_date(item.date or email.received_at),
                    "source_message_id": email.id,
                    "detected_currencies": mentioned,
                    "mentions_card_payment": card_payment,
                }
                if item.confidence is not None and item.confidence < self.settings.confidence_threshold:
                    transaction["should_verify"] = True
                if payload.get("verify"):
                    # banco que no es oficial (el usuario escribió el remitente): todo a Por revisar (plan/30)
                    transaction["should_verify"] = True
                transactions.append(transaction)
                messages_with_tx.setdefault(email.id, []).append(transaction)

            # 5. se crean por tandas mientras se lee, no al final (idempotente por source_message_id)
            if len(messages_with_tx) >= FLUSH_EVERY:
                self._flush(user_id, email_id, transactions, messages_with_tx, accounts, candidates, all_ids,
                            currencies, classes, failures, result, review)
                transactions, messages_with_tx = [], {}
            self._progress(job_id, result)

        self._flush(user_id, email_id, transactions, messages_with_tx, accounts, candidates, all_ids, currencies,
                    classes, failures, result, review)
        self._progress(job_id, result)

        # 6. mover last_run solo si todo salió bien
        if failures:
            raise TransientError(f"{len(failures)} mensaje(s) no se pudieron procesar; se reintenta el job")

        if writes:
            self.db.set_last_run(email_id, sender_email, listing_started,
                                 first_found=len(refs) if first_read else None)
            result.last_run_updated = True

        return result

    def _flush(self, user_id: str, email_id: int, transactions: list[dict[str, Any]],
               messages_with_tx: dict[str, list[dict]], accounts: dict[str, str], candidates: list[str],
               all_ids: list[str], currencies: dict[str, str], classes: dict[str, str], failures: list[str],
               result: JobResult, review: Review | None = None) -> None:
        """Cuentas, moneda, pagos de tarjeta y creación en la API de una tanda; marca sus mensajes.
        En una revisión no crea nada: guarda los candidatos (también los que no tienen cuenta)."""
        if transactions:
            map_account_ids(transactions, accounts, candidates, all_ids)
            flagged = flag_currency_mismatch(transactions, currencies)
            if flagged:
                logger.info("moneda distinta a la de la cuenta: a revisión", extra={"email_id": email_id, "flagged": flagged})
            payments = flag_card_payments(transactions, classes)
            if payments:
                logger.info("pago de tarjeta: entrada en la tarjeta", extra={"email_id": email_id, "payments": payments})
            to_send = []
            for t in transactions:
                if "error" in t and review is None:
                    failures.append(t["source_message_id"])
                    continue
                item = {
                    "account_id": None if "error" in t else t["account_id"],
                    "description": t["description"],
                    "expense": t["expense"],
                    "amount": t["amount"],
                    "date": t["date"],
                    "should_verify": bool(t.get("should_verify", False)),
                    "source_message_id": t["source_message_id"],
                }
                if t.get("card_payment"):
                    item["card_payment"] = True
                hint = str(t.get("account_number") or "").strip()
                if is_account_digits(hint):
                    # los dígitos que vio el LLM: si el usuario cambia la cuenta, Topi los aprende (plan/32)
                    item["source_account_hint"] = hint
                to_send.append(item)

            if review is not None:
                if to_send:
                    self.db.add_review_items(review.id, review.job_key, [review_item(t) for t in to_send])
                result.would_create.extend(to_send)
            elif self.settings.dry_run:
                result.would_create.extend(to_send)
                for t in to_send:
                    logger.info("dry run: crearía transacción", extra={"email_id": email_id, **t})
            elif to_send:
                created = self.api.create_transactions(user_id, to_send)
                ids_by_message: dict[str, list[int]] = {}
                for row in created["transactions"]:
                    ids_by_message.setdefault(row.get("source_message_id"), []).append(int(row["id"]))
                    result.created.append(int(row["id"]))
                result.skipped_api.extend(created["skipped"])
                for message_id in messages_with_tx:
                    if message_id in failures:
                        continue
                    self.db.update_message(email_id, message_id, "transaction", ids_by_message.get(message_id, []))


def review_item(item: dict[str, Any]) -> dict[str, Any]:
    """Un candidato de la revisión: lo mismo que iría a la API, con la fecha como datetime."""
    account_id = item.get("account_id")
    return {
        "account_id": int(account_id) if account_id not in (None, "") else None,
        "description": str(item.get("description") or "")[:500],
        "expense": bool(item["expense"]),
        "amount": item["amount"],
        "date": datetime.strptime(item["date"], API_DATE_FORMAT),
        "should_verify": bool(item.get("should_verify")),
        "card_payment": bool(item.get("card_payment")),
        "source_message_id": item["source_message_id"],
        "source_account_hint": item.get("source_account_hint"),
    }
