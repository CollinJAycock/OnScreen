import { fireEvent, render, screen } from '@testing-library/svelte';
import { readable } from 'svelte/store';

vi.mock('#lib/stores/page.svelte.ts', () => ({
  page: readable({ url: new URL('http://localhost/authors/b1'), params: { id: 'b1' }, state: {} }),
}));
vi.mock('#lib/api.ts', () => ({
  itemApi: {
    get: async () => ({
      id: 'b1', library_id: 'lib', type: 'book_author', title: 'Mary Shelley', genres: [], files: [], updated_at: 1,
      summary: 'An English novelist. ' + 'She wrote. '.repeat(100) + 'The end.',
    }),
    children: async () => ({ items: [], total: 0 }),
  },
  assetUrl: (p: string) => p,
}));

import Page from './+page.svelte';

it('shows the beginning of a long text about an author', async () => {
  localStorage.setItem('onscreen_user', JSON.stringify({ user_id: 'u1', username: 'me', is_admin: false }));
  render(Page);
  await fireEvent.click(await screen.findByRole('button', { name: 'Show more' }));
  expect(screen.getByText(/The end\.$/)).toBeTruthy();
});
