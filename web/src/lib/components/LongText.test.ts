import { fireEvent, render, screen } from '@testing-library/svelte';
import LongText from './LongText.svelte';

const long = 'Weezer is an American rock band. ' + 'They play guitars. '.repeat(60) + 'The end.';

describe('LongText', () => {
  it('shows a short text as it is', () => {
    render(LongText, { text: 'A rock band.' });
    expect(screen.getByText('A rock band.')).toBeTruthy();
    expect(screen.queryByRole('button')).toBeNull();
  });

  it('shows the beginning of a long one, and all of it on demand', async () => {
    render(LongText, { text: long });
    const more = screen.getByRole('button', { name: 'Show more' });
    const text = document.getElementById(more.getAttribute('aria-controls')!)!;
    expect(more.getAttribute('aria-expanded')).toBe('false');
    expect(text.textContent).toMatch(/^Weezer is an American rock band\..*…$/s);
    expect(text.textContent).not.toContain('The end.'); // not for a screen reader either

    await fireEvent.click(more);
    const less = screen.getByRole('button', { name: 'Show less' });
    expect(less).toBe(more); // so it keeps the focus
    expect(less.getAttribute('aria-expanded')).toBe('true');
    expect(text.textContent).toBe(long);
  });

  it('comes back into view when it is short again', async () => {
    const scrolled = vi.spyOn(Element.prototype, 'scrollIntoView').mockImplementation(() => {});
    render(LongText, { text: long });
    await fireEvent.click(screen.getByRole('button', { name: 'Show more' }));
    expect(scrolled).not.toHaveBeenCalled();
    await fireEvent.click(screen.getByRole('button', { name: 'Show less' }));
    expect(screen.getByRole('button', { name: 'Show more' })).toBeTruthy();
    expect(scrolled).toHaveBeenCalledWith({ block: 'nearest' });
    scrolled.mockRestore();
  });

  it('is short again for another text', async () => {
    const { rerender } = render(LongText, { text: long });
    await fireEvent.click(screen.getByRole('button', { name: 'Show more' }));
    await rerender({ text: 'Another band. ' + long });
    expect(screen.getByRole('button', { name: 'Show more' }).getAttribute('aria-expanded')).toBe('false');
  });
});
