import { ActionIcon, rem, useMantineColorScheme } from '@mantine/core';

const iconStyle = { width: rem(18), height: rem(18), display: 'block' };

const SunIcon = () => (
  <svg viewBox="0 0 24 24" fill="currentColor" aria-hidden="true" style={iconStyle}>
    <path d="M12 7a5 5 0 1 0 0 10 5 5 0 0 0 0-10Zm0-5a1 1 0 0 1 1 1v1a1 1 0 1 1-2 0V3a1 1 0 0 1 1-1Zm0 18a1 1 0 0 1 1 1v1a1 1 0 1 1-2 0v-1a1 1 0 0 1 1-1ZM3 11a1 1 0 1 1 0 2H2a1 1 0 1 1 0-2h1Zm19 0a1 1 0 1 1 0 2h-1a1 1 0 1 1 0-2h1ZM5.64 5.64a1 1 0 0 1 1.41 0l.71.71a1 1 0 0 1-1.41 1.41l-.71-.71a1 1 0 0 1 0-1.41Zm12.02 12.02a1 1 0 0 1 1.41 0l.71.71a1 1 0 0 1-1.41 1.41l-.71-.71a1 1 0 0 1 0-1.41ZM18.36 5.64a1 1 0 0 1 0 1.41l-.71.71a1 1 0 1 1-1.41-1.41l.71-.71a1 1 0 0 1 1.41 0ZM6.34 17.66a1 1 0 0 1 0 1.41l-.71.71a1 1 0 0 1-1.41-1.41l.71-.71a1 1 0 0 1 1.41 0Z" />
  </svg>
);

const MoonIcon = () => (
  <svg viewBox="0 0 24 24" fill="currentColor" aria-hidden="true" style={iconStyle}>
    <path d="M20.74 14.3A8.5 8.5 0 0 1 9.7 3.26a1 1 0 0 0-1.3-1.3A10.5 10.5 0 1 0 22.04 15.6a1 1 0 0 0-1.3-1.3Z" />
  </svg>
);

const AutoIcon = () => (
  <svg viewBox="0 0 24 24" fill="currentColor" aria-hidden="true" style={iconStyle}>
    <path d="M12 2a10 10 0 1 0 10 10A10 10 0 0 0 12 2Zm0 2v16a8 8 0 0 0 0-16Z" />
  </svg>
);

const nextScheme = (scheme: string): 'light' | 'dark' | 'auto' => {
  if (scheme === 'light') {
    return 'dark';
  }
  if (scheme === 'dark') {
    return 'auto';
  }
  return 'light';
};

const nextLabel = (scheme: string): string => {
  const next = nextScheme(scheme);
  if (next === 'auto') {
    return 'browser-preferred';
  }
  return next;
};

export const ThemeSelector = () => {
  const { colorScheme, setColorScheme } = useMantineColorScheme();
  const label = `Switch to ${nextLabel(colorScheme)} theme`;

  return (
    <ActionIcon
      color="gray.0"
      variant="subtle"
      title={label}
      aria-label={label}
      size={32}
      onClick={() => setColorScheme(nextScheme(colorScheme))}
    >
      {colorScheme === 'light' ? (
        <SunIcon />
      ) : colorScheme === 'dark' ? (
        <MoonIcon />
      ) : (
        <AutoIcon />
      )}
    </ActionIcon>
  );
};
