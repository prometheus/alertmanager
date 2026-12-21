import { type ReactNode, type RefCallback, useId, useRef } from 'react';

import {
  Alert,
  Box,
  Button,
  CheckIcon,
  Chip,
  Container,
  Divider,
  Drawer,
  EmptyState,
  Fieldset,
  Flex,
  Group,
  MultiSelect,
  NativeSelect,
  Pagination,
  SegmentedControl,
  Skeleton,
  Stack,
  Text,
  TextInput,
  VisuallyHidden,
} from '@mantine/core';
import { useDidUpdate, useDisclosure, useMediaQuery, useResizeObserver } from '@mantine/hooks';
import { useLocation, useSearchParams } from 'react-router-dom';

import { SilenceMatcherFilter } from '@/components/SilenceMatcherFilter';
import { SilencesTable } from '@/components/SilencesTable';
import { SilenceTagDragProvider, useSilenceTagDrop } from '@/components/SilenceTagDrag';
import { SilenceFilterPill, SilenceTag } from '@/components/SilenceTags';
import {
  annotationOptions,
  countSilencesByState,
  decodeSilenceSort,
  encodeAnnotation,
  encodeSilenceSort,
  filterSilences,
  filterSilencesByMatcherSets,
  readSilenceFilters,
  type SilenceActions,
  type SilenceFilters,
  type SilenceSort,
  silenceActions,
  silenceListInput,
  silenceStates,
  sortColumns,
} from '@/data/silenceFilters';
import { useSilences } from '@/data/silences';
import type { Silence } from '@/gen/silence/v3alpha/silence_pb';

import classes from './Silences.page.module.css';
import { usePageTitle } from './usePageTitle';

const sortOptions = [
  { value: '', label: 'Default order' },
  ...sortColumns.flatMap(({ field, label }) => [
    {
      value: encodeSilenceSort({ field, direction: 'asc' }),
      label: `${label} (${field === 'createdBy' ? 'A to Z' : 'earliest first'})`,
    },
    {
      value: encodeSilenceSort({ field, direction: 'desc' }),
      label: `${label} (${field === 'createdBy' ? 'Z to A' : 'latest first'})`,
    },
  ]),
];

type FilterProps = {
  filters: SilenceFilters;
  actions: SilenceActions;
  annotationChoices: ReturnType<typeof annotationOptions>;
  stateCounts?: ReturnType<typeof countSilencesByState>;
};

type FilterPanelProps = FilterProps & {
  inDrawer: boolean;
  sortInDrawer: boolean;
  resetAction?: ReactNode;
};

function SortSilences({
  sort,
  setSort,
  inDrawer,
}: {
  sort?: SilenceSort;
  setSort: SilenceActions['setSort'];
  inDrawer?: boolean;
}) {
  const label = 'Sort silences';
  return (
    <NativeSelect
      size={inDrawer ? 'sm' : 'xs'}
      label={inDrawer ? label : undefined}
      aria-label={inDrawer ? undefined : label}
      data={sortOptions}
      value={sort ? encodeSilenceSort(sort) : ''}
      onChange={(event) => setSort(decodeSilenceSort(event.currentTarget.value))}
    />
  );
}

function AnnotationFilter({
  filters: { annotationMode, annotations },
  actions: { setAnnotationMode, setAnnotationValues, tags },
  annotationChoices,
  inDrawer,
}: FilterProps & { inDrawer: boolean }) {
  const labelID = useId();
  const inputID = useId();
  const dropProps = useSilenceTagDrop((tag) =>
    tag.kind === 'annotation' ? () => tags.addAnnotations([tag.annotation]) : undefined
  );
  return (
    <Stack
      component="section"
      aria-labelledby={labelID}
      className={classes.annotationSection}
      gap={4}
    >
      <Group gap="xs" wrap="nowrap">
        <Text component="h2" id={labelID} size="sm" fw={700}>
          <label htmlFor={inputID}>Annotations</label>
        </Text>
        <SegmentedControl
          size="xs"
          aria-label="Annotation match mode"
          value={annotationMode}
          onChange={setAnnotationMode}
          data={[
            { value: 'and', label: 'AND' },
            { value: 'or', label: 'OR' },
          ]}
        />
      </Group>
      <MultiSelect
        id={inputID}
        mt="auto"
        description="AND matches every pair. OR matches any pair."
        wrapperProps={dropProps}
        placeholder="Find a key or value"
        data={annotationChoices}
        value={annotations.map(encodeAnnotation)}
        onChange={setAnnotationValues}
        renderOption={({ option, checked }) => (
          <>
            {checked && <CheckIcon aria-hidden="true" size={12} style={{ flexShrink: 0 }} />}
            <SilenceTag label={option.label} wrap />
          </>
        )}
        renderPill={({ option, onRemove, disabled }) => (
          <SilenceFilterPill
            label={option.label}
            removeLabel={`Remove annotation ${option.label}`}
            onRemove={onRemove}
            disabled={disabled}
          />
        )}
        searchable
        limit={50}
        clearable
        clearButtonProps={{ 'aria-label': 'Clear annotation filters' }}
        comboboxProps={{ withinPortal: !inDrawer }}
        nothingFoundMessage="No annotations found"
      />
    </Stack>
  );
}

function stateChipLabel(label: string, count?: number) {
  return count === undefined ? label : `${label} (${count})`;
}

function SearchAndStateFilters({
  filters,
  actions: { setStates, setSearch },
  stateCounts,
}: Pick<FilterProps, 'filters' | 'actions' | 'stateCounts'>) {
  const stateLabelID = useId();
  const searchID = useId();
  const changeStates = (selected: string[]) => {
    const states =
      filters.states.length && selected.includes('all')
        ? []
        : selected.filter((state) => state !== 'all');
    setStates(states);
  };

  return (
    <Stack gap={4}>
      <Group className={classes.stateFilter} gap={4} role="group" aria-labelledby={stateLabelID}>
        <Text component="span" id={stateLabelID} size="sm" fw={700}>
          State
        </Text>
        <Chip.Group
          multiple
          value={filters.states.length ? filters.states : ['all']}
          onChange={changeStates}
        >
          <Chip value="all" variant="light">
            {stateChipLabel('All', stateCounts?.total)}
          </Chip>
          {silenceStates.map(({ value, label, color, state }) => (
            <Chip key={value} value={value} color={color} variant="light">
              {stateChipLabel(label, stateCounts?.byState.get(state))}
            </Chip>
          ))}
        </Chip.Group>
      </Group>
      <Group gap="xs" wrap="nowrap" mt="auto">
        <Text component="label" htmlFor={searchID} size="sm" fw={700}>
          Text Search
        </Text>
        <TextInput
          id={searchID}
          flex={1}
          miw={0}
          placeholder="ID, creator, or comment"
          value={filters.search}
          onChange={(event) => setSearch(event.currentTarget.value)}
        />
      </Group>
    </Stack>
  );
}

function SilencesFilters({
  filters,
  actions,
  annotationChoices,
  stateCounts,
  inDrawer,
  sortInDrawer,
  resetAction,
}: FilterPanelProps) {
  return (
    <Stack gap="xs">
      <Group gap="md" align="flex-start" wrap="nowrap">
        <Box className={classes.filterSections} mod={{ drawer: inDrawer }} flex={1} miw={0}>
          <SearchAndStateFilters filters={filters} actions={actions} stateCounts={stateCounts} />
          <AnnotationFilter
            filters={filters}
            actions={actions}
            annotationChoices={annotationChoices}
            inDrawer={inDrawer}
          />
        </Box>
        {resetAction}
      </Group>
      {sortInDrawer && (
        <>
          <Divider />
          <SortSilences sort={filters.sort} setSort={actions.setSort} inDrawer />
        </>
      )}
      <Divider />
      <SilenceMatcherFilter
        sets={filters.matcherSets}
        mode={filters.matcherMode}
        onChange={actions.setMatcherSets}
        onModeChange={actions.setMatcherMode}
        inDrawer={inDrawer}
      />
    </Stack>
  );
}

function fittedRows(height: number, rowHeight: number) {
  return rowHeight ? Math.max(1, Math.floor(height / rowHeight)) : 1;
}

function useSilenceTableSpace() {
  const [tableAreaRef, { width: areaWidth, height: tableAreaHeight }] =
    useResizeObserver<HTMLElement>();
  const [headerRef, { height: headerHeight }] = useResizeObserver<HTMLTableSectionElement>();
  const [rowRef, { height: rowHeight }] = useResizeObserver<HTMLTableRowElement>();
  const [expandedRef, { height: expandedHeight }] = useResizeObserver<HTMLTableRowElement>();
  const bodyHeight = tableAreaHeight - headerHeight;
  return {
    tableAreaRef,
    areaWidth,
    headerRef,
    rowRef,
    expandedRef,
    pageSize: fittedRows(bodyHeight, rowHeight),
    expandedCapacity: expandedHeight ? fittedRows(bodyHeight - expandedHeight, rowHeight) : 1,
    expansionLimit: Math.max(0, Math.floor(bodyHeight - rowHeight - 1)),
  };
}

function silencePageRows(
  silences: Silence[],
  page: number,
  pageSize: number,
  expandedID: string | null,
  expandedCapacity: number
) {
  const offset = (page - 1) * pageSize;
  const rows = silences.slice(offset, offset + pageSize);
  const expandedIndex = rows.findIndex(({ id }) => id === expandedID);
  if (expandedIndex < 0) {
    return { rows, offset, expandedID: undefined };
  }

  // Keep the expanded silence visible when its panel uses space from the other rows.
  const first = Math.max(0, expandedIndex + 1 - expandedCapacity);
  return {
    rows: rows.slice(first, first + expandedCapacity),
    offset: offset + first,
    expandedID: rows[expandedIndex].id,
  };
}

function SilencesResults({
  filters: { page: requestedPage, expandedID, sort },
  silences,
  loaded,
  isPending,
  resultsRef,
  search,
  actions: { setPage, toggleExpanded, toggleSort, tags },
}: {
  filters: Pick<SilenceFilters, 'page' | 'expandedID' | 'sort'>;
  silences: Silence[];
  loaded: boolean;
  isPending: boolean;
  resultsRef: RefCallback<HTMLElement>;
  search: string;
  actions: Pick<SilenceActions, 'setPage' | 'toggleExpanded' | 'toggleSort' | 'tags'>;
}) {
  const {
    tableAreaRef,
    areaWidth,
    headerRef,
    rowRef,
    expandedRef,
    pageSize,
    expandedCapacity,
    expansionLimit,
  } = useSilenceTableSpace();
  const totalPages = Math.ceil(silences.length / pageSize);
  const page = Math.max(1, Math.min(requestedPage, totalPages));
  const {
    rows,
    offset,
    expandedID: visibleExpandedID,
  } = silencePageRows(silences, page, pageSize, expandedID, expandedCapacity);
  const expansion = visibleExpandedID
    ? { id: visibleExpandedID, maxHeight: expansionLimit, ref: expandedRef }
    : undefined;
  const hasRows = rows.length > 0;
  const summary = hasRows
    ? `${offset + 1}–${offset + rows.length} of ${silences.length} silences`
    : loaded && '0 silences match the filters.';

  return (
    <Flex
      component="section"
      aria-label="Silence results"
      direction="column"
      gap="xs"
      flex={1}
      miw={0}
      ref={resultsRef}
      tabIndex={-1}
    >
      {isPending && (
        <Stack gap="xs" role="status" aria-label="Loading silences">
          <Skeleton height={40} />
          <Skeleton height={65} />
          <Skeleton height={65} />
        </Stack>
      )}
      {loaded && !hasRows && (
        <EmptyState
          title="No silences match"
          description="Change the filters or select All to include expired silences."
        />
      )}
      {hasRows && (
        <div className={classes.tableArea} ref={tableAreaRef}>
          <SilencesTable
            silences={rows}
            search={search}
            sort={sort}
            areaWidth={areaWidth}
            headerRef={headerRef}
            rowRef={rowRef}
            expansion={expansion}
            onToggle={toggleExpanded}
            onSort={toggleSort}
            tagActions={tags}
          />
        </div>
      )}
      <div className={hasRows ? classes.footer : VisuallyHidden.classes.root}>
        <Text size="sm" role="status">
          {summary}
        </Text>
        <Pagination
          component="nav"
          className={classes.pagination}
          aria-label="Silence pages"
          total={totalPages}
          value={page}
          onChange={setPage}
          size="sm"
          gap={4}
          hideWithOnePage
          getItemProps={(value) => ({ 'aria-label': `Page ${value}` })}
          getControlProps={(control) => ({ 'aria-label': `${control} page` })}
        />
        {hasRows && (
          <Text className={classes.timezone} size="sm">
            Times in UTC
          </Text>
        )}
      </div>
    </Flex>
  );
}

function SilencesControls({
  filters,
  actions,
  annotationChoices,
  stateCounts,
  refresh,
  refreshing,
}: FilterProps & {
  refresh: () => void;
  refreshing: boolean;
}) {
  const compact = useMediaQuery('(max-width: 48em), (max-height: 42em)', undefined, {
    getInitialValueInEffect: false,
  });
  const sortInDrawer = useMediaQuery('(max-width: 34em), (max-height: 24em)', undefined, {
    getInitialValueInEffect: false,
  });
  const [filtersOpened, { open, close }] = useDisclosure();
  const filtersDrop = useSilenceTagDrop((tag) => {
    if (tag.kind === 'matcher' && tag.source) {
      return;
    }
    return () => {
      if (tag.kind === 'matcher') {
        actions.tags.addMatcher(tag.matcher, filters.matcherSets.length);
      } else {
        actions.tags.addAnnotations([tag.annotation]);
      }
      open();
    };
  });
  const gap = compact ? 4 : 'xs';
  const buttonPadding = compact ? 6 : undefined;
  const resetFiltersButton = (
    <Button
      size="xs"
      px={buttonPadding}
      variant="default"
      disabled={!actions.resetFilters}
      onClick={actions.resetFilters}
    >
      Reset filters
    </Button>
  );
  const filterControls = (
    <SilencesFilters
      filters={filters}
      actions={actions}
      annotationChoices={annotationChoices}
      stateCounts={stateCounts}
      inDrawer={compact}
      sortInDrawer={sortInDrawer}
      resetAction={compact ? undefined : resetFiltersButton}
    />
  );
  return (
    <>
      {compact ? (
        <Drawer.Root opened={filtersOpened} onClose={close} position="right">
          <Drawer.Overlay />
          <Drawer.Content>
            <Drawer.Header>
              <Drawer.Title>Silence filters</Drawer.Title>
              <Group gap="xs" wrap="nowrap">
                {resetFiltersButton}
                <Drawer.CloseButton aria-label="Close filters" />
              </Group>
            </Drawer.Header>
            <Drawer.Body>{filterControls}</Drawer.Body>
          </Drawer.Content>
        </Drawer.Root>
      ) : (
        <Fieldset
          legend="Filters"
          className={classes.filters}
          classNames={{ legend: classes.filtersLegend }}
          m={0}
          px="md"
          pt={4}
          pb="sm"
        >
          {filterControls}
        </Fieldset>
      )}
      <Group gap={gap} role="group" aria-label="Silence list controls">
        {compact && (
          <Button
            {...filtersDrop}
            size="xs"
            px={buttonPadding}
            variant="default"
            aria-haspopup="dialog"
            aria-expanded={filtersOpened}
            onClick={open}
          >
            Filters
          </Button>
        )}
        <Group gap={gap} wrap="nowrap" ml="auto">
          {!sortInDrawer && <SortSilences sort={filters.sort} setSort={actions.setSort} />}
          <Button
            size="xs"
            px={buttonPadding}
            variant="default"
            disabled={!actions.resetView}
            onClick={actions.resetView}
          >
            Reset view
          </Button>
          <Button
            size="xs"
            px={buttonPadding}
            variant="default"
            loading={refreshing}
            onClick={refresh}
          >
            Refresh
          </Button>
          <Button size="xs" px={buttonPadding} disabled>
            New silence
          </Button>
        </Group>
      </Group>
    </>
  );
}

function useSilenceResults(filters: SilenceFilters) {
  const input = silenceListInput(filters);
  const { data, isPending, isError, isRefetching, refetch } = useSilences(input);
  // Counts ignore the state filter. Both reads share the cache when All is selected.
  const allStates = useSilences({ ...input, states: [] });
  const matcherResults = filterSilencesByMatcherSets(data?.silences ?? [], filters);
  const silences = filterSilences(matcherResults, filters);
  const annotationChoices = annotationOptions(matcherResults, filters.annotations);
  const stateCounts =
    allStates.data &&
    countSilencesByState(
      allStates.data === data
        ? silences
        : filterSilences(filterSilencesByMatcherSets(allStates.data.silences, filters), {
            ...filters,
            sort: undefined,
          })
    );

  return {
    data,
    isPending,
    isError,
    silences,
    annotationChoices,
    stateCounts,
    refreshing: isRefetching || allStates.isRefetching,
    refresh: () => {
      void refetch();
      if (filters.states.length > 0) {
        void allStates.refetch();
      }
    },
  };
}

export function SilencesPage() {
  usePageTitle('Silences');
  const { search } = useLocation();
  const [params, setParams] = useSearchParams();
  const resultsRef = useRef<HTMLElement>(null);
  const focusedResult = useRef<Element>(null);
  const filters = readSilenceFilters(params);
  const {
    data,
    isPending,
    isError,
    silences,
    annotationChoices,
    stateCounts,
    refresh,
    refreshing,
  } = useSilenceResults(filters);
  const actions = silenceActions(params, filters, (next, replace) => {
    if (next !== params) {
      const active = document.activeElement;
      focusedResult.current = resultsRef.current?.contains(active) ? active : null;
      setParams(next, { replace });
    }
  });

  useDidUpdate(() => {
    // A filter can remove the focused result or close its tag panel.
    if (focusedResult.current?.isConnected === false && document.activeElement === document.body) {
      resultsRef.current?.focus({ preventScroll: true });
    }
    focusedResult.current = null;
  }, [search]);

  return (
    <Container className={classes.page} size={1440} px={0}>
      <VisuallyHidden component="h1">Silences</VisuallyHidden>
      <SilenceTagDragProvider>
        <SilencesControls
          filters={filters}
          actions={actions}
          annotationChoices={annotationChoices}
          stateCounts={stateCounts}
          refresh={refresh}
          refreshing={refreshing}
        />
        {isError && (
          <Alert color="red" title="Could not load silences">
            {data
              ? 'Showing the last successful result. Select Refresh to try again.'
              : 'Select Refresh to try again.'}
          </Alert>
        )}
        <SilencesResults
          filters={filters}
          silences={silences}
          loaded={!!data}
          isPending={isPending}
          resultsRef={(element) => {
            resultsRef.current = element;
          }}
          search={search}
          actions={actions}
        />
      </SilenceTagDragProvider>
    </Container>
  );
}
