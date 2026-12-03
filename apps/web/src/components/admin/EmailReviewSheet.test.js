// Leer correos (000057): pedir un rango con consentimiento, ver lo encontrado y elegir qué entra.
import { act } from 'react';
import { createRoot } from 'react-dom/client';
import EmailReviewSheet, { selectable, shiftDay } from './EmailReviewSheet';

jest.mock('axios', () => {
  const noop = { use() {} };
  const api = { get: jest.fn(), post: jest.fn(), put: jest.fn(), delete: jest.fn(), interceptors: { request: noop, response: noop } };
  return { __esModule: true, default: { ...api, create: () => api } };
});
global.IS_REACT_ACT_ENVIRONMENT = true;

let container;
let root;
const mount = async (element) => {
  container = document.createElement('div');
  document.body.appendChild(container);
  root = createRoot(container);
  await act(async () => { root.render(element); });
};
afterEach(() => {
  if (!root) return;
  act(() => root.unmount());
  container.remove();
  root = null;
});
const button = (label) => [...document.body.querySelectorAll('button')].find((b) => b.textContent.trim() === label);
const setValue = async (el, value) => {
  const proto = el.tagName === 'TEXTAREA' ? window.HTMLTextAreaElement.prototype : window.HTMLInputElement.prototype;
  Object.getOwnPropertyDescriptor(proto, 'value').set.call(el, value);
  await act(async () => { el.dispatchEvent(new Event('input', { bubbles: true })); });
};

const overview = {
  zone: 'America/Bogota', today: '2026-12-02', max_days: 92,
  accounts: [
    { id: 11, name: 'Ahorros', bank: 'Bancolombia', currency: 'COP', provider: 'gmail', connection: 'j***@gmail.com', broken: false },
    { id: 13, name: 'Vieja', bank: 'Davibank', currency: 'COP', provider: 'gmail', connection: 'o***@gmail.com', broken: true },
  ],
  reviews: [],
};
const ready = {
  id: 9, from: '2026-11-01', to: '2026-11-15', status: 'ready', listed: 6, skipped_seen: 1, extracted: 5,
  no_transaction: 2, failed_messages: 0, jobs_total: 1, jobs_done: 1, jobs_failed: 0, consent_note: 'soporte 1-dic',
};
const items = [
  { id: 1, account_id: 11, account_name: 'Ahorros', currency: 'COP', description: 'Compra Éxito', expense: true, amount: '50000.5', date: '2026-11-03T14:00:00Z', state: 'new' },
  { id: 2, account_id: 11, account_name: 'Ahorros', currency: 'COP', description: 'Nómina', expense: false, amount: '3000000', date: '2026-11-05T14:00:00Z', state: 'new', should_verify: true },
  { id: 3, account_id: 11, account_name: 'Ahorros', currency: 'COP', description: 'Ya está', expense: true, amount: '10', date: '2026-11-06T14:00:00Z', state: 'exists' },
];

test('helpers: días sin zona del navegador y solo lo nuevo se puede incorporar', () => {
  expect(shiftDay('2026-12-02', -6)).toBe('2026-11-26');
  expect(shiftDay('2026-03-01', -1)).toBe('2026-02-28');
  expect(selectable({ state: 'new' })).toBe(true);
  expect(selectable({ state: 'exists' })).toBe(false);
  expect(selectable({ state: 'no_account' })).toBe(false);
});

test('sin nota de consentimiento no se lee; con ella se pide el rango de las cuentas sanas', async () => {
  const api = {
    getEmailReviews: jest.fn().mockResolvedValue(overview),
    createEmailReview: jest.fn().mockResolvedValue({ ...ready, status: 'reading', jobs_done: 0 }),
    getEmailReview: jest.fn(),
    applyEmailReview: jest.fn(),
    discardEmailReview: jest.fn(),
  };
  await mount(<EmailReviewSheet user={{ id: 'u1', name: 'ana' }} onClose={() => {}} api={api} />);
  expect(document.body.textContent).toContain('Política de privacidad §4');
  expect(document.body.textContent).toContain('conexión caída');
  const read = button('Leer estos correos');
  expect(read.disabled).toBe(true);

  await setValue(document.body.querySelector('textarea'), 'Escribió a soporte');
  expect(button('Leer estos correos').disabled).toBe(false);
  await act(async () => { button('Leer estos correos').click(); });

  expect(api.createEmailReview).toHaveBeenCalledWith('u1', {
    account_ids: [11], from: '2026-11-26', to: '2026-12-02', reprocess: false, consent_note: 'Escribió a soporte',
  });
  expect(document.body.textContent).toContain('Leyendo');
});

test('resumen, lo nuevo marcado por defecto e incorporar solo lo elegido', async () => {
  const api = {
    getEmailReviews: jest.fn().mockResolvedValue({ ...overview, reviews: [ready] }),
    createEmailReview: jest.fn(),
    getEmailReview: jest.fn().mockResolvedValue({ review: ready, items }),
    applyEmailReview: jest.fn().mockResolvedValue({ approved: 1, created: 1, skipped: 0 }),
    discardEmailReview: jest.fn(),
  };
  await mount(<EmailReviewSheet user={{ id: 'u1', name: 'ana' }} onClose={() => {}} api={api} />);
  const row = [...document.body.querySelectorAll('button')].find((b) => b.textContent.includes('Por decidir'));
  await act(async () => { row.click(); });

  expect(document.body.textContent).toContain('3 movimientos: 2 nuevos, 1 ya registrados');
  expect(document.body.textContent).toContain('Irá a Por revisar');
  const boxes = [...document.body.querySelectorAll('ul[aria-label="Movimientos encontrados"] input[type=checkbox]')];
  expect(boxes.map((b) => b.checked)).toEqual([true, true, false]);
  expect(boxes[2].disabled).toBe(true);

  await act(async () => { boxes[1].click(); });
  await act(async () => { button('Incorporar 1').click(); });
  expect(api.applyEmailReview).toHaveBeenCalledWith('u1', 9, [1]);
  expect(document.body.textContent).toContain('1 movimientos nuevos');
});

test('descartar vuelve a la lista', async () => {
  const api = {
    getEmailReviews: jest.fn().mockResolvedValue({ ...overview, reviews: [ready] }),
    createEmailReview: jest.fn(),
    getEmailReview: jest.fn().mockResolvedValue({ review: ready, items }),
    applyEmailReview: jest.fn(),
    discardEmailReview: jest.fn().mockResolvedValue(null),
  };
  await mount(<EmailReviewSheet user={{ id: 'u1', name: 'ana' }} onClose={() => {}} api={api} />);
  const row = [...document.body.querySelectorAll('button')].find((b) => b.textContent.includes('Por decidir'));
  await act(async () => { row.click(); });
  await act(async () => { button('Descartar todo').click(); });
  expect(api.discardEmailReview).toHaveBeenCalledWith('u1', 9);
  expect(api.getEmailReviews).toHaveBeenCalledTimes(2);
  expect(button('Leer estos correos')).toBeTruthy();
});
