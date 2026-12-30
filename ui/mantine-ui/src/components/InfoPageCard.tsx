// import { IconProps } from "@tabler/icons-react";
import type { ComponentType, FC, ReactNode, SVGProps } from 'react';

import { Card, em, Group } from '@mantine/core';

const infoPageCardTitleIconStyle = { width: em(17.5), height: em(17.5) };

const InfoPageCard: FC<{
  children: ReactNode;
  title?: string;
  icon?: ComponentType<SVGProps<SVGSVGElement>>;
}> = ({ children, title, icon: Icon }) => {
  return (
    <Card shadow="xs" withBorder p="md">
      {title && (
        <Group component="h2" wrap="nowrap" mt={0} ml="xs" mb="sm" gap="xs" fz="xl" fw={600}>
          {Icon && <Icon aria-hidden="true" style={infoPageCardTitleIconStyle} />}
          {title}
        </Group>
      )}
      {children}
    </Card>
  );
};

export default InfoPageCard;
