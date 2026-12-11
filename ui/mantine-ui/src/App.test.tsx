import { render, screen } from '@testing-library/react';

import App from './App';
import headerClasses from './components/Header.module.css';

afterEach(() => {
  window.location.hash = '';
});

describe('App routing', () => {
  it('renders routes from the URL hash', () => {
    window.location.hash = '#/alerts';

    render(<App />);

    expect(screen.getByText('Alerts List')).toBeInTheDocument();
  });

  it('applies the header style class', () => {
    render(<App />);

    expect(screen.getByRole('banner')).toHaveClass(headerClasses.header);
  });

  // jsdom renders a fixed 1024px viewport, so only the desktop layout is testable.
  it('shows the desktop navigation and hides the mobile menu', () => {
    render(<App />);

    expect(screen.getByRole('link', { name: 'Alerts' })).toBeVisible();
    expect(screen.getByRole('link', { name: 'Silences' })).toBeVisible();
    expect(screen.getByRole('button', { name: 'Status' })).toBeVisible();
    expect(screen.queryByRole('button', { name: 'Toggle navigation menu' })).toBeNull();
  });
});
