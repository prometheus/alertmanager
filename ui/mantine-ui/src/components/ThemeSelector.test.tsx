import { MantineProvider } from '@mantine/core';
import { render, screen } from '@testing-library/react';
import userEvent from '@testing-library/user-event';

import { ThemeSelector } from './ThemeSelector';

const renderSelector = () =>
  render(
    <MantineProvider defaultColorScheme="light">
      <ThemeSelector />
    </MantineProvider>
  );

describe('ThemeSelector', () => {
  it('cycles through light, dark, and auto color schemes', async () => {
    const user = userEvent.setup();
    renderSelector();

    const button = screen.getByRole('button', { name: 'Switch to dark theme' });
    expect(button).toBeInTheDocument();

    await user.click(button);
    expect(screen.getByRole('button', { name: 'Switch to browser-preferred theme' })).toBeInTheDocument();

    await user.click(screen.getByRole('button', { name: 'Switch to browser-preferred theme' }));
    expect(screen.getByRole('button', { name: 'Switch to light theme' })).toBeInTheDocument();

    await user.click(screen.getByRole('button', { name: 'Switch to light theme' }));
    expect(screen.getByRole('button', { name: 'Switch to dark theme' })).toBeInTheDocument();
  });
});
