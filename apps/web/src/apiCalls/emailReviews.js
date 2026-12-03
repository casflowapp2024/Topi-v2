import axios from 'axios';

// Leer correos por rango con revisión (migración 000057): una persona por llamada, solo con su consentimiento.
// Admin y auditado. Los días van en la zona de la persona (la API los convierte a UTC).
const base = () => process.env.REACT_APP_API_URL;
const config = () => ({
  headers: {
    Authorization: `Bearer ${localStorage.getItem('token')}`,
    Accept: 'application/json',
  },
});
const unwrap = (res) => res?.data?.data;
const path = (userId) => `${base()}/admin/users/${encodeURIComponent(userId)}/email-reviews`;

// { zone, today, max_days, accounts: [{ id, name, bank, currency, provider, connection, broken }], reviews: [...] }
export const getEmailReviews = async (userId) => unwrap(await axios.get(path(userId), config()));

// body: { account_ids, from, to, reprocess, consent_note } → la revisión en "reading"
export const createEmailReview = async (userId, body) => unwrap(await axios.post(path(userId), body, config()));

// { review, items: [{ id, account_id, account_name, currency, description, expense, amount, date, should_verify, card_payment, state }] }
export const getEmailReview = async (userId, reviewId) => unwrap(await axios.get(`${path(userId)}/${reviewId}`, config()));

// { approved, created, skipped }
export const applyEmailReview = async (userId, reviewId, itemIds) =>
  unwrap(await axios.post(`${path(userId)}/${reviewId}/apply`, { item_ids: itemIds }, config()));

export const discardEmailReview = async (userId, reviewId) =>
  unwrap(await axios.post(`${path(userId)}/${reviewId}/discard`, {}, config()));
