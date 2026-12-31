/*
Copyright (C) 2023-2026 QuantumNous

This program is free software: you can redistribute it and/or modify
it under the terms of the GNU Affero General Public License as
published by the Free Software Foundation, either version 3 of the
License, or (at your option) any later version.

This program is distributed in the hope that it will be useful,
but WITHOUT ANY WARRANTY; without even the implied warranty of
MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
GNU Affero General Public License for more details.

You should have received a copy of the GNU Affero General Public License
along with this program. If not, see <https://www.gnu.org/licenses/>.

For commercial licensing, please contact support@quantumnous.com
*/
import { useQuery } from '@tanstack/react-query'
import { getRouteApi } from '@tanstack/react-router'
import { useMemo } from 'react'
import { useTranslation } from 'react-i18next'

import { DataTablePage, useDataTable } from '@/components/data-table'
import { ErrorState } from '@/components/error-state'
import { NativeSelect, NativeSelectOption } from '@/components/ui/native-select'
import {
  useModelPricing,
  useCanEditModelPricing,
} from '@/features/model-pricing/api'
import { useMediaQuery } from '@/hooks'
import { useStatus } from '@/hooks/use-status'
import { useTableUrlState } from '@/hooks/use-table-url-state'
import {
  getServerMessage,
  requireServerSuccess,
} from '@/lib/server-error-message'

import { getModels, searchModels, getVendors } from '../api'
import { DEFAULT_PAGE_SIZE } from '../constants'
import { modelsQueryKeys, vendorsQueryKeys } from '../lib'
import type { ChannelState, ModelSquareState } from '../types'
import { DataTableBulkActions } from './data-table-bulk-actions'
import { useModelsColumns } from './models-columns'
import { useModels } from './models-provider'

const route = getRouteApi('/_authenticated/models/$section')

export function ModelsTable() {
  const { t } = useTranslation()
  const { selectedVendor } = useModels()
  const isMobile = useMediaQuery('(max-width: 640px)')

  const search = route.useSearch()
  const navigate = route.useNavigate()
  const { status, loading: statusLoading } = useStatus()
  const compact = status?.desirecore_console === true
  const canPrice = useCanEditModelPricing()
  const defaultScope = compact && !search.vendor?.length ? 'configured' : 'all'
  const requested = compact ? (search.channel_state ?? defaultScope) : 'all'
  const scope = requested === 'unpriced' && !canPrice ? defaultScope : requested
  const channelState = scope === 'all' ? undefined : scope

  // URL state management
  const {
    globalFilter,
    onGlobalFilterChange,
    columnFilters,
    onColumnFiltersChange,
    pagination,
    onPaginationChange,
    ensurePageInRange,
  } = useTableUrlState({
    search,
    navigate,
    pagination: {
      defaultPage: 1,
      defaultPageSize: isMobile ? 10 : DEFAULT_PAGE_SIZE,
    },
    globalFilter: { enabled: true, key: 'filter' },
    columnFilters: [
      { columnId: 'status', searchKey: 'status', type: 'array' },
      { columnId: 'square_state', searchKey: 'square_state', type: 'array' },
      { columnId: 'vendor_id', searchKey: 'vendor', type: 'array' },
      { columnId: 'sync_official', searchKey: 'sync', type: 'array' },
    ],
  })

  // Extract filters from column filters
  const statusFilter =
    (columnFilters.find((f) => f.id === 'status')?.value as string[]) || []
  const squareState = compact
    ? undefined
    : (
        columnFilters.find((f) => f.id === 'square_state')?.value as
          | ModelSquareState[]
          | undefined
      )?.[0]
  const vendorFilter =
    (columnFilters.find((f) => f.id === 'vendor_id')?.value as string[]) || []
  const syncFilter =
    (columnFilters.find((f) => f.id === 'sync_official')?.value as string[]) ||
    []

  // Fetch vendors for filter
  const { data: vendorsData } = useQuery({
    queryKey: vendorsQueryKeys.list(),
    queryFn: async () =>
      requireServerSuccess(await getVendors({ page_size: 1000 })),
  })

  const vendors = useMemo(
    () => vendorsData?.data?.items || [],
    [vendorsData?.data?.items]
  )

  const vendorOptions = useMemo(() => {
    return vendors.map((v) => ({
      label: v.name,
      value: String(v.id),
    }))
  }, [vendors])

  // Apply selected vendor from context or filter
  const activeVendorFilter =
    selectedVendor ||
    (vendorFilter.length > 0 && !vendorFilter.includes('all')
      ? vendorFilter[0]
      : undefined)

  const statusFilterValue =
    !compact && statusFilter.length > 0 && !statusFilter.includes('all')
      ? statusFilter[0]
      : undefined
  const syncFilterValue =
    syncFilter.length > 0 && !syncFilter.includes('all')
      ? syncFilter[0]
      : undefined

  // Use search API whenever any filter is active so status/sync are applied server-side
  const shouldSearch = Boolean(
    globalFilter?.trim() ||
    activeVendorFilter ||
    statusFilterValue ||
    squareState ||
    syncFilterValue
  )

  const listParams = {
    include_channel_models: true,
    channel_state: channelState,
    p: pagination.pageIndex + 1,
    page_size: pagination.pageSize,
  }
  const params = shouldSearch
    ? {
        ...listParams,
        keyword: globalFilter,
        vendor: activeVendorFilter,
        status: statusFilterValue,
        square_state: squareState,
        sync_official: syncFilterValue,
      }
    : listParams
  const { data, isLoading, isFetching, isError, error, refetch } = useQuery({
    enabled: !statusLoading,
    queryKey: modelsQueryKeys.list(params),
    queryFn: async () =>
      requireServerSuccess(
        'keyword' in params
          ? await searchModels(params)
          : await getModels(params)
      ),
  })

  const models = data?.data?.items || []
  const totalCount = data?.data?.total || 0
  const vendorCounts = data?.data?.vendor_counts

  // Columns configuration
  const pricingQuery = useModelPricing(
    models
      .filter((item) => item.name_rule === 0)
      .map((item) => item.model_name),
    models.length > 0
  )
  let pricingState: 'loading' | 'error' | undefined
  if (pricingQuery.isError) pricingState = 'error'
  else if (pricingQuery.isLoading) pricingState = 'loading'
  const columns = useModelsColumns(
    vendors,
    pricingQuery.data,
    pricingState,
    compact
  )

  // React Table instance
  const { table } = useDataTable({
    data: models,
    getRowId: (model) =>
      model.id > 0 ? `metadata:${model.id}` : `channel:${model.model_name}`,
    columns,
    totalCount,
    initialColumnVisibility: {
      square_state: !compact,
      description: false,
      id: false,
      vendor_id: false,
      name_rule: false,
      endpoints: false,
      created_time: false,
      updated_time: false,
      status: false,
    },
    columnFilters,
    pagination,
    globalFilter,
    enableRowSelection: true,
    onColumnFiltersChange,
    onPaginationChange,
    onGlobalFilterChange,
    manualPagination: true,
    manualFiltering: true,
    ensurePageInRange,
  })

  // Prepare filter options
  const vendorFilterOptions = [
    {
      label: `${t('All Vendors')}${vendorCounts?.all ? ` (${vendorCounts.all})` : ''}`,
      value: 'all',
    },
    ...vendorOptions.map((option) => ({
      label: `${option.label}${vendorCounts?.[option.value] ? ` (${vendorCounts[option.value]})` : ''}`,
      value: option.value,
    })),
  ]

  if (isError || data?.success === false) {
    return (
      <ErrorState
        description={error?.message ?? getServerMessage(data)}
        onRetry={() => void refetch()}
      />
    )
  }

  let emptyDescription = t('Try adjusting your search')
  if (!shouldSearch && scope === 'configured') {
    emptyDescription = t(
      'Add models to a channel or select All models to see metadata without a channel.'
    )
  } else if (!shouldSearch && !channelState) {
    emptyDescription = t(
      'No models available. Create your first model to get started.'
    )
  }

  return (
    <DataTablePage
      showMobileBulkActions
      mobileProps={{ enableRowSelection: true }}
      table={table}
      columns={columns}
      isLoading={isLoading || statusLoading}
      isFetching={isFetching}
      emptyTitle={t('No Models Found')}
      emptyDescription={emptyDescription}
      skeletonKeyPrefix='model-skeleton'
      applyHeaderSize
      pinnedColumns={[
        { columnId: 'model_name', side: 'left' },
        { columnId: 'actions', side: 'right' },
      ]}
      toolbarProps={{
        searchPlaceholder: t('Filter by model name...'),
        additionalSearch: compact && (
          <NativeSelect
            aria-label={t('Model scope')}
            value={scope}
            onChange={(event) => {
              const value = event.target.value as ChannelState | 'all'
              table.resetRowSelection()
              void navigate({
                search: (prev) => ({ ...prev, channel_state: value, page: 1 }),
              })
            }}
          >
            <NativeSelectOption value='configured'>
              {t('Channel models')}
            </NativeSelectOption>
            {canPrice && (
              <NativeSelectOption value='unpriced'>
                {t('Unset price models')}
              </NativeSelectOption>
            )}
            <NativeSelectOption value='unconfigured'>
              {t('Metadata only')}
            </NativeSelectOption>
            <NativeSelectOption value='offline'>
              {t('No available channels')}
            </NativeSelectOption>
            <NativeSelectOption value='all'>
              {t('All models')}
            </NativeSelectOption>
          </NativeSelect>
        ),
        searchDebounceMs: 500,
        filters: [
          ...(compact
            ? []
            : [
                {
                  columnId: 'status',
                  title: t('Display policy'),
                  options: [
                    { label: t('Allowed'), value: 'enabled' },
                    { label: t('Not listed'), value: 'disabled' },
                  ],
                  singleSelect: true,
                },
                {
                  columnId: 'square_state',
                  title: t('Model square visibility'),
                  options: [
                    { label: t('Displayed'), value: 'visible' },
                    { label: t('Unavailable'), value: 'unavailable' },
                    { label: t('Listing hidden'), value: 'hidden' },
                    { label: t('Partly shown'), value: 'partial' },
                  ],
                  singleSelect: true,
                },
              ]),
          {
            columnId: 'vendor_id',
            title: t('Vendor'),
            options: vendorFilterOptions,
            singleSelect: true,
          },
          {
            columnId: 'sync_official',
            title: t('Sync policy'),
            options: [
              { label: t('Allow updates'), value: 'yes' },
              { label: t('Keep local'), value: 'no' },
            ],
            singleSelect: true,
          },
        ],
      }}
      bulkActions={<DataTableBulkActions table={table} />}
    />
  )
}
