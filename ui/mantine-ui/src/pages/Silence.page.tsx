import { useEffect } from 'react';

import {
  Alert,
  Anchor,
  Box,
  Button,
  Code,
  DataList,
  EmptyState,
  Group,
  Skeleton,
  Stack,
  Text,
  Title,
} from '@mantine/core';
import { useClipboard } from '@mantine/hooks';
import {
  Link,
  useHref,
  useLocation,
  useNavigate,
  useParams,
  useSearchParams,
} from 'react-router-dom';

import InfoPageCard from '@/components/InfoPageCard';
import InfoPageStack from '@/components/InfoPageStack';
import { SilenceStateBadge, SilenceTime } from '@/components/SilenceFields';
import { SilenceAnnotations, SilenceMatcherSets } from '@/components/SilenceTags';
import {
  listAnnotations,
  readSilenceFilters,
  type SilenceTagActions,
  silenceActions,
  silenceListInput,
} from '@/data/silenceFilters';
import { useSilence } from '@/data/silences';
import { type Silence, SilenceState } from '@/gen/silence/v3alpha/silence_pb';

import classes from './Silence.page.module.css';
import { usePageTitle } from './usePageTitle';

function DetailField({ label, children }: { label: string; children: React.ReactNode }) {
  return (
    <DataList.Item>
      <DataList.ItemLabel>{label}</DataList.ItemLabel>
      <DataList.ItemValue>{children}</DataList.ItemValue>
    </DataList.Item>
  );
}

function SilenceID({ id, link }: { id: string; link: string }) {
  const { copy, copied, error } = useClipboard();
  return (
    <>
      <Group gap="xs">
        <Code className={classes.value}>{id}</Code>
        <Button.Group aria-label="Copy silence details">
          <Button size="compact-xs" variant="default" onClick={() => copy(id)}>
            Copy ID
          </Button>
          <Button size="compact-xs" variant="default" onClick={() => copy(link)}>
            Copy link
          </Button>
        </Button.Group>
      </Group>
      <Text size="xs" role="status">
        {error ? 'Could not copy to clipboard.' : copied && 'Copied to clipboard.'}
      </Text>
    </>
  );
}

function SilenceDetails({
  silence,
  tagActions: { addMatcher, addMatcherSet, addAnnotations },
}: {
  silence: Silence;
  tagActions: SilenceTagActions;
}) {
  const { pathname } = useLocation();
  const href = useHref(pathname);
  const link = new URL(href, window.location.href).href;

  return (
    <>
      <InfoPageCard title="Details">
        <DataList
          withDivider
          labelWidth="min(7.5rem, 40%)"
          classNames={{ itemLabel: classes.label, itemValue: classes.value }}
        >
          <DetailField label="ID">
            <SilenceID key={silence.id} id={silence.id} link={link} />
          </DetailField>
          <DetailField label="Created by">{silence.createdBy || '—'}</DetailField>
          <DetailField label="Comment">{silence.comment || '—'}</DetailField>
          <DetailField label="Starts">
            <SilenceTime value={silence.startsAt} />
          </DetailField>
          <DetailField label="Ends">
            <SilenceTime value={silence.endsAt} />
          </DetailField>
          <DetailField label="Last updated">
            <SilenceTime value={silence.updatedAt} />
          </DetailField>
        </DataList>
      </InfoPageCard>
      <section id="matchers" className={classes.section} aria-label="Matcher sets">
        <InfoPageCard title="Matcher sets">
          <Stack gap="xs">
            <Text size="sm" c="dimmed">
              All matchers in a set must match. Any set can match.
            </Text>
            <SilenceMatcherSets
              sets={silence.matcherSets}
              addMatcher={addMatcher}
              addMatcherSet={addMatcherSet}
            />
          </Stack>
        </InfoPageCard>
      </section>
      {silence.receiverMatcherSets.length > 0 && (
        <InfoPageCard title="Receiver matcher sets">
          <Stack gap="xs">
            <Text size="sm" c="dimmed">
              Alertmanager does not use these matchers for muting.
            </Text>
            <SilenceMatcherSets sets={silence.receiverMatcherSets} />
          </Stack>
        </InfoPageCard>
      )}
      <section id="annotations" className={classes.section} aria-label="Annotations">
        <InfoPageCard>
          <SilenceAnnotations
            annotations={listAnnotations(silence)}
            addAnnotations={addAnnotations}
          />
        </InfoPageCard>
      </section>
    </>
  );
}

function SilenceActions({ state }: { state?: SilenceState }) {
  return (
    <Group gap="xs">
      {state === SilenceState.EXPIRED ? (
        <Button disabled>Recreate</Button>
      ) : (
        <>
          <Button disabled>Edit</Button>
          <Button disabled>Expire</Button>
        </>
      )}
      <Text size="sm" c="dimmed">
        Silence changes are not available in this UI.
      </Text>
    </Group>
  );
}

function SilenceHeading({ search, silence }: { search: string; silence?: Silence | null }) {
  const state = silence?.status?.state;
  const name = silence?.comment.trim() || 'Silence';
  usePageTitle(silence === null ? 'Silence not found' : name);

  return (
    <Stack gap="xs" align="flex-start">
      <Anchor component={Link} to={{ pathname: '/silences', search }}>
        Back to silences
      </Anchor>
      <Group gap="xs" wrap="nowrap" maw="100%">
        <Title order={1} className={classes.title}>
          {name}
        </Title>
        {silence && (
          <Box display="flex" flex="none">
            <SilenceStateBadge state={state} />
          </Box>
        )}
      </Group>
      {silence && <SilenceActions state={state} />}
    </Stack>
  );
}

export function SilencePage() {
  const { id = '' } = useParams();
  const { hash, search } = useLocation();
  const navigate = useNavigate();
  const [params] = useSearchParams();
  const filters = readSilenceFilters(params);
  const { data: silence, isPending, isError, refetch } = useSilence(id, silenceListInput(filters));
  const loaded = Boolean(silence);
  const { tags } = silenceActions(params, filters, (next) =>
    navigate({ pathname: '/silences', search: next.toString() })
  );

  useEffect(() => {
    if (loaded && hash) {
      document.getElementById(hash.slice(1))?.scrollIntoView();
    }
  }, [hash, loaded]);

  return (
    <InfoPageStack>
      <SilenceHeading search={search} silence={silence} />
      {isError && (
        <Alert color="red" title="Could not load silence">
          <Group gap="xs">
            {silence && <Text size="sm">Showing the last successful result.</Text>}
            <Button size="compact-sm" variant="default" onClick={() => void refetch()}>
              Try again
            </Button>
          </Group>
        </Alert>
      )}
      {isPending && <Skeleton height={220} role="status" aria-label="Loading silence" />}
      {silence === null && !isError && (
        <EmptyState title="Silence not found" description="The silence may have been removed." />
      )}
      {silence && <SilenceDetails silence={silence} tagActions={tags} />}
    </InfoPageStack>
  );
}
